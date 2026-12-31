// Package appstore stores AI applications as uploaded: per name, numbered
// versions that each hold the uploaded files and the script a node runs.
//
// Everything lives on disk under one root directory and is read back at
// startup:
//
//	<root>/<name>/<version>/files/<file>    uploaded files
//	<root>/<name>/<version>/script.sh       deployment script
//	<root>/<name>/<version>/meta.json       version, file digests, ports, creation time
//
// A deleted application keeps its highest version directory, marked in its meta
// file and without the uploaded content. The number of a version is therefore
// never given to another content, which an approval of the version relies on.
//
// A version is written in a staging directory under the root and renamed into
// place, so a crash mid-upload never leaves a half written version behind.
package appstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// Names inside a version directory.
const (
	// FilesDir holds the uploaded files of a version.
	FilesDir = "files"
	// ScriptFile holds the deployment script of a version.
	ScriptFile = "script.sh"
	// MetaFile holds the version number, file digests and creation time.
	MetaFile = "meta.json"
)

// DefaultMaxUploadBytes bounds one upload when the caller sets no bound.
const DefaultMaxUploadBytes int64 = 256 << 20

const (
	dirPerm    = 0o750
	filePerm   = 0o640
	scriptPerm = 0o750
	// stagingDir holds versions being written and the marks of applications
	// being deleted. Its leading "." keeps it apart from application names.
	stagingDir = ".staging"
	// deletedScript stands in for the script of a deleted version.
	deletedScript = "echo 'this application version was deleted' >&2\nexit 1\n"
)

// ErrNotFound is returned when no application has a name.
var ErrNotFound = errors.New("ai application not found")

// ErrVersionNotFound is returned when an application has no version of a
// number.
var ErrVersionNotFound = errors.New("ai application version not found")

// ErrTooLarge is returned when an upload exceeds the upload bound.
var ErrTooLarge = errors.New("ai application upload too large")

// File is one file of an upload.
type File struct {
	// Name is the file name, checked with model.ValidateAppFileNames.
	Name string
	// Content is read to its end once.
	Content io.Reader
}

// Store holds the registered applications, keyed by name.
type Store struct {
	mu        sync.RWMutex
	root      string
	maxUpload int64
	apps      map[string][]model.AppVersion
	// last is the highest version number each name ever had, deleted
	// applications included.
	last map[string]int
}

// metaBody is the layout of a version's meta file. The script is kept in its
// own file so a node receives it unchanged.
type metaBody struct {
	Version   int             `json:"version"`
	Files     []model.AppFile `json:"files"`
	Ports     []int           `json:"ports,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	// Deleted says that this version and every one below it were deleted.
	Deleted bool `json:"deleted,omitempty"`
}

// Open builds a Store on the directory root, creating it when missing, and
// reads back every version under it. maxUploadBytes bounds the script and files
// of one upload together; zero or less takes DefaultMaxUploadBytes.
//
// Versions left in staging by an interrupted upload or deletion are removed.
func Open(root string, maxUploadBytes int64) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("ai application store directory is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve ai application store directory %q: %w", root, err)
	}
	if maxUploadBytes <= 0 {
		maxUploadBytes = DefaultMaxUploadBytes
	}
	s := &Store{root: abs, maxUpload: maxUploadBytes, apps: make(map[string][]model.AppVersion), last: make(map[string]int)}

	if err := os.MkdirAll(abs, dirPerm); err != nil {
		return nil, fmt.Errorf("failed to prepare ai application store %q: %w", abs, err)
	}
	staging := filepath.Join(abs, stagingDir)
	if err := os.RemoveAll(staging); err != nil {
		return nil, fmt.Errorf("failed to clear ai application staging %q: %w", staging, err)
	}
	if err := os.MkdirAll(staging, dirPerm); err != nil {
		return nil, fmt.Errorf("failed to prepare ai application staging %q: %w", staging, err)
	}

	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, fmt.Errorf("failed to read ai application store %q: %w", abs, err)
	}
	versionCount := 0
	for _, entry := range entries {
		if entry.Name() == stagingDir {
			continue
		}
		if !entry.IsDir() {
			return nil, fmt.Errorf("ai application store %q holds %q, which is not an application directory", abs, entry.Name())
		}
		versions, err := s.load(entry.Name())
		if err != nil {
			return nil, err
		}
		if len(versions) > 0 {
			s.apps[entry.Name()] = versions
			versionCount += len(versions)
		}
	}
	log.Info().Str("dir", abs).Int("apps", len(s.apps)).Int("versions", versionCount).
		Int64("maxUploadBytes", maxUploadBytes).Msg("Loaded AI application store")
	return s, nil
}

// load reads every version of one application directory, oldest first.
func (s *Store) load(name string) ([]model.AppVersion, error) {
	if err := model.ValidateAppName(name); err != nil {
		return nil, fmt.Errorf("ai application store %q holds an invalid application directory %q: %w", s.root, name, err)
	}
	dir := filepath.Join(s.root, name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to read ai application %q: %w", dir, err)
	}
	numbers := make([]int, 0, len(entries))
	for _, entry := range entries {
		number, err := strconv.Atoi(entry.Name())
		if err != nil || !entry.IsDir() || number < 1 || strconv.Itoa(number) != entry.Name() {
			return nil, fmt.Errorf("ai application %q holds %q, which is not a version directory", dir, entry.Name())
		}
		numbers = append(numbers, number)
	}
	// From the highest down: a deleted version ends the list, and what a
	// deletion that was cut short left below it is not read.
	slices.Sort(numbers)
	versions := make([]model.AppVersion, 0, len(numbers))
	for _, number := range slices.Backward(numbers) {
		versionDir := filepath.Join(dir, strconv.Itoa(number))
		v, deleted, err := readVersion(versionDir)
		if err != nil {
			return nil, err
		}
		if v.Version != number {
			return nil, fmt.Errorf("ai application version %q records version %d", versionDir, v.Version)
		}
		if deleted {
			s.clearDeleted(name, number)
			break
		}
		versions = append(versions, *v)
	}
	if len(numbers) > 0 {
		s.last[name] = numbers[len(numbers)-1]
	}
	slices.Reverse(versions)
	return versions, nil
}

// clearDeleted removes what the version directories of a deleted application
// hold, up to version number, but keeps that one with its meta file. A failure
// is logged and made up for at the next start.
func (s *Store) clearDeleted(name string, number int) {
	dir := filepath.Join(s.root, name)
	kept := filepath.Join(dir, strconv.Itoa(number))
	errs := []error{os.RemoveAll(filepath.Join(kept, FilesDir)),
		os.WriteFile(filepath.Join(kept, ScriptFile), []byte(deletedScript), scriptPerm)}
	entries, err := os.ReadDir(dir)
	errs = append(errs, err)
	for _, entry := range entries {
		if n, err := strconv.Atoi(entry.Name()); err == nil && n < number {
			errs = append(errs, os.RemoveAll(filepath.Join(dir, entry.Name())))
		}
	}
	if err := errors.Join(errs...); err != nil {
		log.Warn().Err(err).Str("app", name).Msg("Failed to remove deleted AI application files; they are removed at the next start")
	}
}

// readVersion reads a version directory. deleted says that the version was
// deleted: only its number is then read.
func readVersion(dir string) (version *model.AppVersion, deleted bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, MetaFile))
	if err != nil {
		return nil, false, fmt.Errorf("failed to read ai application version %q: %w", dir, err)
	}
	var meta metaBody
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, false, fmt.Errorf("failed to decode ai application version %q: %w", dir, err)
	}
	if meta.Deleted {
		return &model.AppVersion{Version: meta.Version}, true, nil
	}
	script, err := os.ReadFile(filepath.Join(dir, ScriptFile))
	if err != nil {
		return nil, false, fmt.Errorf("failed to read ai application script %q: %w", dir, err)
	}
	v := model.AppVersion{Version: meta.Version, Script: string(script), Files: meta.Files, Ports: meta.Ports,
		CreatedAt: meta.CreatedAt}
	if v.Files == nil {
		v.Files = []model.AppFile{}
	}
	if err := v.Validate(); err != nil {
		return nil, false, fmt.Errorf("ai application version %q is invalid: %w", dir, err)
	}
	for _, f := range v.Files {
		info, err := os.Stat(filepath.Join(dir, FilesDir, f.Name))
		if err != nil {
			return nil, false, fmt.Errorf("ai application version %q misses file %q: %w", dir, f.Name, err)
		}
		if info.Size() != f.SizeBytes {
			return nil, false, fmt.Errorf("ai application version %q file %q is %d bytes, meta says %d", dir, f.Name, info.Size(), f.SizeBytes)
		}
	}
	return &v, false, nil
}

// MaxUploadBytes reports the bound on the script and files of one upload.
func (s *Store) MaxUploadBytes() int64 {
	return s.maxUpload
}

// Register stores script, the ports the application serves and files as the
// next version of the application name: version 1 for a new name, one above
// the highest version it ever had otherwise. Files keep their order. The script and files
// together may not exceed MaxUploadBytes.
func (s *Store) Register(ctx context.Context, name, script string, ports []int, files []File) (*model.AppVersion, error) {
	if err := model.ValidateAppName(name); err != nil {
		return nil, err
	}
	if err := model.ValidateAppScript(script); err != nil {
		return nil, err
	}
	if err := model.ValidateAppPorts("ports", ports); err != nil {
		return nil, err
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name
	}
	if err := model.ValidateAppFileNames(names); err != nil {
		return nil, err
	}
	remaining := s.maxUpload - int64(len(script))
	if remaining < 0 {
		return nil, s.tooLarge()
	}

	staged, err := os.MkdirTemp(filepath.Join(s.root, stagingDir), name+"-*")
	if err != nil {
		return nil, fmt.Errorf("failed to stage ai application %q: %w", name, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(staged)
		}
	}()

	if err := os.Mkdir(filepath.Join(staged, FilesDir), dirPerm); err != nil {
		return nil, fmt.Errorf("failed to stage ai application %q: %w", name, err)
	}
	stored := make([]model.AppFile, 0, len(files))
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		written, err := writeFile(filepath.Join(staged, FilesDir, f.Name), f.Content, remaining)
		if err != nil {
			if errors.Is(err, ErrTooLarge) {
				return nil, s.tooLarge()
			}
			return nil, fmt.Errorf("failed to stage ai application %q file %q: %w", name, f.Name, err)
		}
		remaining -= written.SizeBytes
		written.Name = f.Name
		stored = append(stored, written)
	}
	if err := os.WriteFile(filepath.Join(staged, ScriptFile), []byte(script), scriptPerm); err != nil {
		return nil, fmt.Errorf("failed to stage ai application %q script: %w", name, err)
	}
	// MkdirTemp creates 0700; the version directory gets the store's mode.
	if err := os.Chmod(staged, dirPerm); err != nil {
		return nil, fmt.Errorf("failed to stage ai application %q: %w", name, err)
	}

	v := model.AppVersion{Script: script, Files: stored, Ports: slices.Clone(ports),
		CreatedAt: time.Now().UTC().Truncate(time.Second)}

	s.mu.Lock()
	defer s.mu.Unlock()
	existing := s.apps[name]
	v.Version = s.last[name] + 1
	meta, err := json.MarshalIndent(metaBody{Version: v.Version, Files: v.Files, Ports: v.Ports, CreatedAt: v.CreatedAt}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to encode ai application %q meta: %w", name, err)
	}
	if err := os.WriteFile(filepath.Join(staged, MetaFile), append(meta, '\n'), filePerm); err != nil {
		return nil, fmt.Errorf("failed to stage ai application %q meta: %w", name, err)
	}
	appDir := filepath.Join(s.root, name)
	if err := os.MkdirAll(appDir, dirPerm); err != nil {
		return nil, fmt.Errorf("failed to prepare ai application %q: %w", appDir, err)
	}
	if err := os.Rename(staged, filepath.Join(appDir, strconv.Itoa(v.Version))); err != nil {
		return nil, fmt.Errorf("failed to store ai application %q version %d: %w", name, v.Version, err)
	}
	committed = true
	s.apps[name] = append(existing, v)
	s.last[name] = v.Version

	log.Info().Str("app", name).Int("version", v.Version).Int("files", len(v.Files)).
		Msg("Registered AI application version")
	out := cloneVersion(v)
	return &out, nil
}

// writeFile copies content to path, refusing more than limit bytes, and
// reports its size and digest.
func writeFile(path string, content io.Reader, limit int64) (model.AppFile, error) {
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return model.AppFile{}, err
	}
	digest := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, digest), io.LimitReader(content, limit+1))
	closeErr := out.Close()
	if copyErr != nil {
		return model.AppFile{}, copyErr
	}
	if closeErr != nil {
		return model.AppFile{}, closeErr
	}
	if n > limit {
		return model.AppFile{}, ErrTooLarge
	}
	return model.AppFile{SizeBytes: n, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}

func (s *Store) tooLarge() error {
	return fmt.Errorf("%w: the script and files together must be at most %d bytes", ErrTooLarge, s.maxUpload)
}

// Get reads one application with every version.
func (s *Store) Get(ctx context.Context, name string) (*model.App, error) {
	s.mu.RLock()
	versions, ok := s.apps[name]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	app := cloneApp(name, versions)
	return &app, nil
}

// GetVersion reads one version of an application.
func (s *Store) GetVersion(ctx context.Context, name string, version int) (*model.AppVersion, error) {
	app, err := s.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	v, ok := app.Version(version)
	if !ok {
		return nil, fmt.Errorf("%w: %s version %d", ErrVersionNotFound, name, version)
	}
	return v, nil
}

// List reads every application, ordered by name.
func (s *Store) List(ctx context.Context) []model.App {
	s.mu.RLock()
	out := make([]model.App, 0, len(s.apps))
	for name, versions := range s.apps {
		out = append(out, cloneApp(name, versions))
	}
	s.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Delete removes an application with every version, from memory and disk. The
// number of its highest version stays taken.
func (s *Store) Delete(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	versions, ok := s.apps[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	// Marking the highest version deletes the application at once. Removing
	// the content can then fail without leaving a partial application.
	highest := versions[len(versions)-1]
	if err := s.markDeleted(name, highest); err != nil {
		return fmt.Errorf("failed to delete ai application %q: %w", name, err)
	}
	delete(s.apps, name)
	s.clearDeleted(name, highest.Version)
	log.Info().Str("app", name).Msg("Deleted AI application")
	return nil
}

func (s *Store) markDeleted(name string, v model.AppVersion) error {
	meta, err := json.MarshalIndent(metaBody{Version: v.Version, Files: []model.AppFile{}, CreatedAt: v.CreatedAt, Deleted: true}, "", "  ")
	if err != nil {
		return err
	}
	staged := filepath.Join(s.root, stagingDir, "deleted-"+name)
	if err := os.WriteFile(staged, append(meta, '\n'), filePerm); err != nil {
		_ = os.Remove(staged)
		return err
	}
	if err := os.Rename(staged, filepath.Join(s.root, name, strconv.Itoa(v.Version), MetaFile)); err != nil {
		_ = os.Remove(staged)
		return err
	}
	return nil
}

// Path reports the directory of one version: FilesDir and ScriptFile inside it
// are what a node receives. The directory belongs to the store; a caller copies
// from it and changes nothing in it.
func (s *Store) Path(name string, version int) (string, error) {
	s.mu.RLock()
	versions, ok := s.apps[name]
	s.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if !slices.ContainsFunc(versions, func(v model.AppVersion) bool { return v.Version == version }) {
		return "", fmt.Errorf("%w: %s version %d", ErrVersionNotFound, name, version)
	}
	return filepath.Join(s.root, name, strconv.Itoa(version)), nil
}

func cloneApp(name string, versions []model.AppVersion) model.App {
	app := model.App{Name: name, Versions: make([]model.AppVersion, len(versions))}
	for i, v := range versions {
		app.Versions[i] = cloneVersion(v)
	}
	return app
}

func cloneVersion(v model.AppVersion) model.AppVersion {
	v.Files = slices.Clone(v.Files)
	v.Ports = slices.Clone(v.Ports)
	if v.Files == nil {
		v.Files = []model.AppFile{}
	}
	return v
}
