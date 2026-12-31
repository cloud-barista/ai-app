package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/catalogsync"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/modelcat"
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

// ErrNoDockerHubAccount is what DockerHubCredentials returns when it could
// look and there is no account.
var ErrNoDockerHubAccount = errors.New("no Docker Hub account is registered")

// DockerHubCredentials returns a Docker Hub account name and a personal
// access token of it, or ErrNoDockerHubAccount. Any other error means they
// could not be read.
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
// s.Credentials. Without one the fetch goes on anonymously. problem is empty
// when that is because there is no account, and says what is wrong when there
// is or may be one that could not be used: the repositories an anonymous
// caller is not shown are then not known to be gone.
func (s *DockerModelRunner) login(ctx context.Context, opt catalogsync.Options) (bearer, problem string) {
	if s.Credentials == nil {
		return "", ""
	}
	const anonymous = "Docker Model Runner models are listed anonymously, which Docker Hub stops at 100 repositories"
	username, token, err := s.Credentials(ctx)
	if errors.Is(err, ErrNoDockerHubAccount) {
		log.Warn().Err(err).Msg("Not logged in to Docker Hub: " + anonymous)
		return "", ""
	}
	if err != nil {
		// The error may name an address, and the problem is given out by
		// the API: it goes to the log only.
		log.Warn().Err(err).Msg("Could not read the Docker Hub credentials: " + anonymous)
		return "", "the Docker Hub account could not be read (see the server log)"
	}
	if username == "" || token == "" {
		log.Warn().Msg("The Docker Hub credentials have no username or no token: " + anonymous)
		return "", "the registered Docker Hub account has no user name or no token"
	}
	bearer, err = s.hubToken(ctx, opt, username, token)
	if err != nil {
		log.Warn().Err(err).Msg("Docker Hub login failed: " + anonymous)
		return "", "Docker Hub login failed: " + err.Error()
	}
	log.Info().Msg("Logged in to Docker Hub: Docker Model Runner models are all listed, not only the first 100 repositories")
	return bearer, ""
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
// and a refused later page ends the listing with what was read so far.
//
// The fetch is incomplete when there is an account that could not be used,
// when a later page of an anonymous listing failed in another way, and when
// the tags of a repository could not be read.
func (s *DockerModelRunner) Fetch(ctx context.Context, opt catalogsync.Options) ([]model.Model, error) {
	n := limit(opt)
	bearer, problem := s.login(ctx, opt)
	var problems []string
	if problem != "" {
		problems = append(problems, problem+"; only what Docker Hub lists to an anonymous caller was read")
	}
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
			err = fmt.Errorf("listing page %d of the %s repositories: %w", page, dmrNamespace, err)
			if page == 1 || bearer != "" {
				return nil, err
			}
			if !answered(err, http.StatusForbidden) {
				problems = append(problems, err.Error())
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
	truncated := len(problems) > 0
	var failed unread
	forEach(ctx, len(names), fetchWorkers, func(i int) {
		m, err := s.fetchOne(ctx, opt, bearer, names[i], descriptions[i])
		if err != nil {
			failed.add(catalogsync.ModelID("dmr", names[i]), err)
		}
		results[i] = m
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(failed.ids) > 0 {
		problems = append(problems, failed.reason("the tags", "repositories", len(names)))
	}
	var out []model.Model
	for _, m := range results {
		if m != nil {
			out = append(out, *m)
		}
	}
	out = keepValid(out)
	if len(problems) > 0 {
		return out, &catalogsync.Incomplete{
			Gaps:   modelcat.Gaps{Truncated: truncated, Unread: failed.ids},
			Reason: strings.Join(problems, "; "),
		}
	}
	return out, nil
}

// fetchOne reads the tags of one repository. It returns no model and no
// error for a repository that is gone or has no tag that names a format, and
// the error when its tags could not be read.
func (s *DockerModelRunner) fetchOne(ctx context.Context, opt catalogsync.Options, bearer, name, description string) (*model.Model, error) {
	u := fmt.Sprintf("%s/v2/namespaces/%s/repositories/%s/tags?page_size=100", s.HubURL, dmrNamespace, url.PathEscape(name))
	var tags dmrTagPage
	if err := getJSONAs(ctx, opt, u, "", bearer, &tags); err != nil {
		if answered(err, http.StatusNotFound) {
			return nil, nil
		}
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
