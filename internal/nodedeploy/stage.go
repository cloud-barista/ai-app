package nodedeploy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/appstore"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// Names of the files this service writes into a stage folder. Those it adds
// next to the files of an application start with "." so that no uploaded
// file, whose name cannot, takes their place.
const (
	// EnvFile holds the env of the request, read by docker compose and
	// exported before an application script runs.
	EnvFile = ".env"
	// ScriptFile is the application script, run by copy-and-run.yml.
	ScriptFile = ".aiapp-run.sh"
	// ComposeFile is the compose file of an inference service.
	ComposeFile = "docker-compose.yml"
	// ManifestFile lists the other files of the stage folder, one name per
	// line. It is copied to the node with them, and the next deployment of
	// the same work key removes the files the previous manifest lists and the
	// new one does not.
	ManifestFile = ".aiapp-files"
)

// Stage files hold env values and the API key of a vllm service, so other
// accounts of the host have no access to them. Semaphore reads them as another
// user (uid 1001 in its image) through the group: it runs with the group of
// this service (group_add in docker-compose.yml), or the stage root is set-GID
// with a group of Semaphore, which the folders made under it take over.
const (
	stageDirPerm    = 0o750
	stageFilePerm   = 0o640
	stageScriptPerm = 0o750
)

// appSnapshotDir is the folder under that of a deployment that holds the
// files of its application, as they were when the request was accepted. No
// node folder has its name, which starts with a cloud name.
const appSnapshotDir = ".app"

// cspPattern is what a cloud name read from CB-Tumblebug may look like. It
// becomes part of a folder name, so anything else is refused rather than
// cleaned.
var cspPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// stageDir is <root>/<deployment id>/<csp>-<node id>. It refuses a cloud name
// that is not a plain name, and any result that is not a folder two levels
// below root.
func stageDir(root, deploymentID, csp, nodeID string) (string, error) {
	if !cspPattern.MatchString(csp) {
		return "", fmt.Errorf("node %q reports cloud %q, which is not a plain name ([a-z0-9][a-z0-9-]*)", nodeID, csp)
	}
	dir := filepath.Join(root, deploymentID, csp+"-"+nodeID)
	rel, err := filepath.Rel(filepath.Clean(root), dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) ||
		len(strings.Split(rel, string(filepath.Separator))) != 2 {
		return "", fmt.Errorf("stage folder %q is not a folder of a deployment under %q", dir, root)
	}
	return dir, nil
}

// makeStageDir creates dir and its deployment folder readable by Semaphore.
func makeStageDir(root, dir string) error {
	if !filepath.IsAbs(root) {
		return fmt.Errorf("stage root %q is not an absolute path", root)
	}
	if err := os.MkdirAll(dir, stageDirPerm); err != nil {
		return fmt.Errorf("failed to create stage folder %q: %w", dir, err)
	}
	// MkdirAll applies the umask; the folders between root and dir are made
	// readable explicitly.
	for p := dir; p != root && strings.HasPrefix(p, root); p = filepath.Dir(p) {
		if err := setPerm(p, stageDirPerm); err != nil {
			return fmt.Errorf("failed to open stage folder %q to Semaphore: %w", p, err)
		}
	}
	return nil
}

// setPerm gives path the permission bits perm where they differ. A folder that
// has them already is left alone: a chmod by a user outside its group takes the
// set-GID bit off.
func setPerm(path string, perm os.FileMode) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm() == perm {
		return nil
	}
	return os.Chmod(path, perm|info.Mode()&os.ModeSetgid)
}

// closeStageRoot takes the access of other accounts off the stage root, and
// so off everything an earlier release left readable under it.
func closeStageRoot(root string) error {
	info, err := os.Stat(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSticky != 0 {
		return fmt.Errorf("%q is a folder shared by every account, such as /tmp", root)
	}
	return setPerm(root, info.Mode().Perm()&^0o007)
}

// writeStageFile writes one file with perm, whatever the umask.
func writeStageFile(path string, content []byte, perm os.FileMode) error {
	if err := os.WriteFile(path, content, perm); err != nil {
		return fmt.Errorf("failed to write stage file %q: %w", path, err)
	}
	if err := setPerm(path, perm); err != nil {
		return fmt.Errorf("failed to set the mode of stage file %q: %w", path, err)
	}
	return nil
}

// envFileContent renders env as a .env file, one NAME='value' per line in
// name order. Values hold no line break and no single quote (checked by
// model.ValidateDeployEnv), so single quotes keep docker compose from
// interpolating them and bash from expanding them.
func envFileContent(deploymentID string, env map[string]string) []byte {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by the AI-App service for deployment %s.\n", deploymentID)
	for _, name := range names {
		fmt.Fprintf(&b, "%s='%s'\n", name, env[name])
	}
	return []byte(b.String())
}

// writeManifest lists the files of dir, except the manifest itself, in
// ManifestFile.
func writeManifest(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("failed to read stage folder %q: %w", dir, err)
	}
	var b strings.Builder
	for _, entry := range entries {
		if entry.Name() == ManifestFile {
			continue
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("stage folder %q holds %q, which is not a regular file", dir, entry.Name())
		}
		b.WriteString(entry.Name())
		b.WriteByte('\n')
	}
	return writeStageFile(filepath.Join(dir, ManifestFile), []byte(b.String()), stageFilePerm)
}

// snapshotApp copies the files and the script of application version v from
// versionDir, its folder in the application store, into dir. An application can
// be deleted and uploaded again under its name while a deployment of it runs,
// so every file has to be the one v describes.
func snapshotApp(root, versionDir, dir string, v *model.AppVersion) error {
	if err := makeStageDir(root, dir); err != nil {
		return err
	}
	for _, f := range v.Files {
		digest, err := copyFile(filepath.Join(versionDir, appstore.FilesDir, f.Name), filepath.Join(dir, f.Name), stageFilePerm)
		if err != nil {
			return err
		}
		if digest != f.SHA256 {
			return fmt.Errorf("application file %q changed after the deployment was accepted", f.Name)
		}
	}
	return writeStageFile(filepath.Join(dir, ScriptFile), []byte(v.Script), stageScriptPerm)
}

// stageApp copies the application snapshot in snapshotDir into dir.
func stageApp(snapshotDir, dir string) error {
	entries, err := os.ReadDir(snapshotDir)
	if err != nil {
		return fmt.Errorf("failed to read application files %q: %w", snapshotDir, err)
	}
	for _, entry := range entries {
		perm := os.FileMode(stageFilePerm)
		if entry.Name() == ScriptFile {
			perm = stageScriptPerm
		}
		if _, err := copyFile(filepath.Join(snapshotDir, entry.Name()), filepath.Join(dir, entry.Name()), perm); err != nil {
			return err
		}
	}
	return nil
}

// cleanStages removes the stage folders nothing needs any more. Semaphore
// reads one only while the playbooks of its node run, and no later deployment
// reads that of an earlier one. What is kept, for an operator to look into, is
// the folder of the latest deployment of each work key on each node, and that
// of the latest dry run, until it is taken down.
//
// Only folders a record names are removed: another service may use the same
// stage root. A folder that cannot be removed is tried again the next time.
func (s *Service) cleanStages() {
	root := s.opts.StageRoot
	if !filepath.IsAbs(root) {
		return
	}
	s.stageMu.Lock()
	defer s.stageMu.Unlock()
	type slot struct {
		target, workKey string
		dryRun          bool
	}
	taken := make(map[slot]bool)
	removed := make(map[string][]int)
	for _, d := range s.store.List() {
		place, err := placementFor(&d.Request)
		if err != nil {
			continue
		}
		busy := inProgress(d.Status)
		for i, n := range d.Nodes {
			if n.StageDir == "" || n.Node == nil {
				continue
			}
			if n.Status != model.NodeDeployRemoved || busy {
				at := slot{n.Target.Key(), place.WorkKey, d.DryRun}
				latest := !taken[at]
				taken[at] = true
				if latest || busy {
					continue
				}
			}
			if dir, err := stageDir(root, d.ID, n.Node.CSP, n.Target.NodeID); err != nil || dir != n.StageDir {
				continue
			}
			if err := os.RemoveAll(n.StageDir); err != nil {
				log.Warn().Str("error", err.Error()).Str("deploymentId", d.ID).Msg("Failed to remove a stage folder")
				continue
			}
			removed[d.ID] = append(removed[d.ID], i)
		}
		if !busy && filepath.IsLocal(d.ID) && filepath.Base(d.ID) == d.ID {
			_ = os.RemoveAll(filepath.Join(root, d.ID, appSnapshotDir))
			_ = os.Remove(filepath.Join(root, d.ID))
		}
	}
	if len(removed) == 0 {
		return
	}
	if err := s.store.forgetStageDirs(removed); err != nil {
		log.Error().Err(err).Msg("Failed to record the stage folders removed")
	}
	log.Info().Int("deployments", len(removed)).Msg("Removed stage folders no longer needed")
}

// copyFile copies src to the new file dst and returns the hex SHA-256 digest of
// what it copied.
func copyFile(src, dst string, perm os.FileMode) (digest string, err error) {
	in, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("failed to read %q: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return "", fmt.Errorf("failed to create stage file %q: %w", dst, err)
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("failed to write stage file %q: %w", dst, cerr)
		}
	}()
	sum := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, sum), in); err != nil {
		return "", fmt.Errorf("failed to write stage file %q: %w", dst, err)
	}
	if err := setPerm(dst, perm); err != nil {
		return "", fmt.Errorf("failed to set the mode of stage file %q: %w", dst, err)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
