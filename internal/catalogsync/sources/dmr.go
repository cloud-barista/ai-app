package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/catalogsync"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// dmrNamespace is the Docker Hub namespace Docker Model Runner models are
// published in.
const dmrNamespace = "ai"

// Artifact formats a Docker Model Runner tag names that the
// docker-model-runner profile does not load.
const (
	formatSafetensors = "safetensors"
	formatMLX         = "mlx"
)

// ggufQuant matches the tag part that names a GGUF quantization, such as
// Q4_K_M, q8_0, IQ4_XS, F16, BF16 or MXFP4.
var ggufQuant = regexp.MustCompile(`(?i)^(i?q[0-9][a-z0-9_]*|f16|f32|bf16|mxfp4)$`)

// DockerHubCredentials returns a Docker Hub account name and a personal
// access token of it. An error means they could not be read.
type DockerHubCredentials func(ctx context.Context) (username, token string, err error)

// DockerModelRunner lists the Docker Model Runner models in the ai namespace
// of Docker Hub, one artifact per tag.
type DockerModelRunner struct {
	// HubURL is the Docker Hub address, without a trailing slash.
	HubURL string
	// Credentials, when set, is asked for a Docker Hub account before every
	// fetch, and the fetch is made logged in as it. Docker Hub lists only the
	// first 100 repositories to an anonymous caller. Nil lists anonymously.
	Credentials DockerHubCredentials
}

// NewDockerModelRunner returns the source for Docker Hub's ai namespace.
func NewDockerModelRunner() *DockerModelRunner {
	return &DockerModelRunner{HubURL: "https://hub.docker.com"}
}

// Name implements catalogsync.Source.
func (s *DockerModelRunner) Name() string { return model.OriginDockerModelRunner }

type dmrRepoPage struct {
	Next    string `json:"next"`
	Results []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"results"`
}

type dmrTagPage struct {
	Results []struct {
		Name     string `json:"name"`
		FullSize int64  `json:"full_size"`
	} `json:"results"`
}

// login returns the bearer token Docker Hub gives the account of
// s.Credentials. It returns "" when there are no credentials, they cannot be
// read or Docker Hub refuses them: the fetch then goes on anonymously, and
// the log says why.
func (s *DockerModelRunner) login(ctx context.Context, opt catalogsync.Options) string {
	if s.Credentials == nil {
		return ""
	}
	const anonymous = "Docker Model Runner models are listed anonymously, which Docker Hub stops at 100 repositories"
	username, token, err := s.Credentials(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read the Docker Hub credentials: " + anonymous)
		return ""
	}
	if username == "" || token == "" {
		log.Warn().Msg("The Docker Hub credentials have no username or no token: " + anonymous)
		return ""
	}
	bearer, err := s.hubToken(ctx, opt, username, token)
	if err != nil {
		log.Warn().Err(err).Msg("Docker Hub login failed: " + anonymous)
		return ""
	}
	log.Info().Msg("Logged in to Docker Hub: Docker Model Runner models are all listed, not only the first 100 repositories")
	return bearer
}

// hubToken exchanges an account name and a personal access token for the
// bearer token the Docker Hub API takes.
func (s *DockerModelRunner) hubToken(ctx context.Context, opt catalogsync.Options, username, token string) (string, error) {
	payload, err := json.Marshal(map[string]string{"identifier": username, "secret": token})
	if err != nil {
		return "", err
	}
	u := s.HubURL + "/v2/auth/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := opt.HTTPClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("POST %s: %w", u, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("POST %s: %s", u, resp.Status)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("POST %s: decode: %w", u, err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("POST %s: the answer has no access_token", u)
	}
	return out.AccessToken, nil
}

// Fetch implements catalogsync.Source. Logged in, which it is when
// s.Credentials gives an account Docker Hub accepts, it lists every
// repository of the namespace. Anonymously it lists up to opt.Limit of them:
// Docker Hub refuses anonymous paging past the first 100 entries with 403,
// and a refused later page ends the listing with what was read so far. A repository whose tags cannot be read is left out.
func (s *DockerModelRunner) Fetch(ctx context.Context, opt catalogsync.Options) ([]model.Model, error) {
	n := limit(opt)
	bearer := s.login(ctx, opt)
	pageSize := min(n, 100)
	if bearer != "" {
		// The sync limit defaults to the 100 repositories an anonymous
		// caller gets, so a logged-in listing that kept to it would read
		// no more than before. Logged in, the whole namespace is read.
		n, pageSize = math.MaxInt, 100
	}
	var names, descriptions []string
	for page := 1; len(names) < n; page++ {
		u := fmt.Sprintf("%s/v2/namespaces/%s/repositories?page_size=%d&page=%d", s.HubURL, dmrNamespace, pageSize, page)
		var p dmrRepoPage
		if err := getJSONAs(ctx, opt, u, "", bearer, &p); err != nil {
			// Docker Hub refuses an anonymous caller the pages past the
			// first 100 repositories, so there a later page that fails
			// is the end of the listing. Logged in, every page is given,
			// and one that fails would leave a listing that looks whole
			// and marks the models it misses stale.
			if page == 1 || bearer != "" {
				return nil, fmt.Errorf("listing page %d of the %s repositories: %w", page, dmrNamespace, err)
			}
			break
		}
		for _, r := range p.Results {
			if len(names) < n && r.Name != "" {
				names = append(names, r.Name)
				descriptions = append(descriptions, strings.TrimSpace(r.Description))
			}
		}
		if p.Next == "" || len(p.Results) == 0 {
			break
		}
	}

	results := make([]*model.Model, len(names))
	var failed atomic.Int64
	forEach(ctx, len(names), fetchWorkers, func(i int) {
		m, err := s.fetchOne(ctx, opt, bearer, names[i], descriptions[i])
		if err != nil {
			failed.Add(1)
		}
		results[i] = m
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if n := failed.Load(); n > 0 {
		log.Warn().Int64("repositories", n).Int("listed", len(names)).
			Msg("Docker Hub did not give the tags of some Docker Model Runner repositories; they are left out of this run")
	}
	var out []model.Model
	for _, m := range results {
		if m != nil {
			out = append(out, *m)
		}
	}
	return keepValid(out), nil
}

// fetchOne reads the tags of one repository. It returns no model and no
// error for a repository without a tag that names a format, and the error
// when its tags could not be read.
func (s *DockerModelRunner) fetchOne(ctx context.Context, opt catalogsync.Options, bearer, name, description string) (*model.Model, error) {
	u := fmt.Sprintf("%s/v2/namespaces/%s/repositories/%s/tags?page_size=100", s.HubURL, dmrNamespace, url.PathEscape(name))
	var tags dmrTagPage
	if err := getJSONAs(ctx, opt, u, "", bearer, &tags); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var arts []model.Artifact
	for _, t := range tags.Results {
		format, precision := dmrTagFormat(name, t.Name)
		if format == "" {
			continue
		}
		// Only a GGUF tag is deployable: the docker-model-runner profile is
		// the llama.cpp image, which loads neither safetensors nor MLX.
		runtimes := []model.RuntimeCompat{}
		if format == model.FormatGGUF {
			runtimes = append(runtimes, model.RuntimeCompat{RuntimeID: model.RuntimeDockerModelRunner})
		}
		arts = append(arts, model.Artifact{
			ID:        artifactID(t.Name, seen),
			Source:    model.OriginDockerModelRunner,
			Ref:       dmrNamespace + "/" + name + ":" + t.Name,
			Format:    format,
			Precision: precision,
			SizeGiB:   gib(t.FullSize),
			Runtimes:  runtimes,
		})
	}
	if len(arts) == 0 {
		return nil, nil
	}
	m := &model.Model{
		ID:          catalogsync.ModelID("dmr", name),
		Name:        name,
		Description: description,
		Artifacts:   arts,
		Origin:      model.OriginDockerModelRunner,
	}
	// Docker Hub states no task. The only task given is embedding, and only
	// when the repository name says "embed"; that is a guess from the name.
	if namesEmbedding(name) {
		m.Tasks = []string{taskEmbedding}
		m.InputModalities = modalities(taskEmbedding)
	}
	return m, nil
}

// dmrTagFormat reads the artifact format and precision a tag names. Tags are
// "<size>-<quantization>", "<size>-safetensors", "<size>-mlx-<bits>",
// "<size>" or "latest". A repository named "*-vllm" or "*-safetensors" holds
// safetensors in every tag. A tag that names no format in a repository that
// does not either is skipped: format "" is returned.
func dmrTagFormat(repo, tag string) (format, precision string) {
	repoFormat := ""
	if strings.HasSuffix(repo, "-vllm") || strings.HasSuffix(repo, "-safetensors") {
		repoFormat = formatSafetensors
	}
	parts := strings.Split(tag, "-")
	last := parts[len(parts)-1]
	for i, p := range parts {
		switch strings.ToLower(p) {
		case "safetensors":
			return formatSafetensors, ""
		case "mlx":
			if i+1 < len(parts) {
				return formatMLX, strings.Join(parts[i+1:], "-")
			}
			return formatMLX, ""
		}
	}
	if ggufQuant.MatchString(last) {
		if repoFormat != "" {
			return repoFormat, last
		}
		return model.FormatGGUF, last
	}
	return repoFormat, ""
}
