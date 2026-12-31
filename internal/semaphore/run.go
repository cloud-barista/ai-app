package semaphore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	// RepositoryName is the project repository that points at the playbook folder.
	RepositoryName = "aiapp-playbooks"
	// EnvironmentName is the empty environment every template is bound to. A
	// template without an environment cannot start a task in v2.12.17.
	EnvironmentName = "aiapp-empty"
	// PlaceholderInventoryName is the empty inventory every template is bound
	// to. v2.12.17 refuses a template without an inventory, and a template
	// bound to a run's own inventory would keep that inventory, and its key,
	// from being deleted. Tasks never run with it: each is started with the
	// inventory of its run.
	PlaceholderInventoryName = "aiapp-no-hosts"

	defaultPollInterval = 5 * time.Second
	defaultTimeout      = 30 * time.Minute
	// cleanupTimeout bounds everything a run does once its task ended or its
	// caller is gone: stopping the task, reading its log and deleting what the
	// run registered. With createTimeout before it, it stays below the time a
	// service that stops gives its deployments.
	cleanupTimeout = 45 * time.Second
	// cleanupReserve is the part of cleanupTimeout only the deletions get, so
	// that a task that does not stop cannot keep the key from being deleted.
	cleanupReserve = 20 * time.Second
	// createTimeout bounds a call that registers a key or an inventory or
	// starts a task. Such a call is not cut short when the caller's context
	// ends: Semaphore may have done it already, and without the answer there
	// is no ID to clean up by.
	createTimeout = 15 * time.Second
	// findTries bounds how often a resource whose create call was not
	// answered is looked for, since Semaphore may still be at it.
	findTries = 3
	// stopPolls bounds how many times a stopped task is asked whether it ended.
	stopPolls = 10
	// outputPolls bounds how many more times the log of an ended task is read
	// while it still grows.
	outputPolls = 15
	// maxPollFailures is how many status checks in a row may fail before the
	// task is given up, two minutes at the default interval: a Semaphore that
	// restarts, or a proxy in front of it that answers 502 for a while, says
	// nothing about the task.
	maxPollFailures = 24
	// maxNameLength keeps generated resource names readable in the Semaphore UI.
	maxNameLength = 48

	redactedText = "<redacted>"
)

var (
	hostPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:_-]*$`)
	userPattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	playbookPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*\.ya?ml$`)
	namePattern     = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	ansiPattern     = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
)

// RunSpec is one playbook run against one node.
type RunSpec struct {
	// Name labels the key and inventory registered for the run, for example
	// "<deployment id>-<csp>-<node id>". A random suffix keeps runs apart.
	Name string
	Host string
	// Port is the SSH port. Zero means 22.
	Port int
	User string
	// PrivateKey is registered for the run only and deleted afterwards. It is
	// masked out of the output and of every error.
	PrivateKey string
	// Playbook is the playbook file, relative to the playbook folder.
	Playbook string
	// ExtraVars are passed to the playbook as extra variables.
	ExtraVars map[string]any
	// Progress, when set, is called once the task is started and after every
	// status check while it runs, with the task, its status and the log so
	// far (the private key masked out). It is not called once the task ended;
	// the RunResult carries the final status and the settled log. It runs on
	// the goroutine of Run and must not block.
	Progress func(RunProgress)
}

// RunProgress is what a running task looks like at one status check.
type RunProgress struct {
	TaskID  int
	TaskURL string
	// Status is the Semaphore task status seen: waiting, starting, running or
	// stopping while it runs.
	Status string
	// Output is the task log so far, one line per entry, colour codes removed.
	// It is nil when the log could not be read at this check.
	Output []string
}

// RunResult is the outcome of a Run.
type RunResult struct {
	// TaskID is zero when the task never started.
	TaskID int `json:"taskId"`
	// TaskURL is the task page in the Semaphore web UI. Empty when the task
	// never started or no UI URL is configured.
	TaskURL string `json:"taskUrl,omitempty"`
	// Status is the final Semaphore task status, or the last one seen when the
	// run timed out or was cancelled. Empty when the task never started.
	Status string `json:"status"`
	// Output is the task log, one line per entry, colour codes removed.
	Output []string `json:"output"`
	// CleanupErrors lists the registered resources that could not be deleted.
	// A key named here may still be stored in Semaphore.
	CleanupErrors []string `json:"cleanupErrors,omitempty"`
}

// Succeeded reports whether the task ended in success.
func (r *RunResult) Succeeded() bool { return r != nil && r.Status == StatusSuccess }

// Run runs a playbook against one node and waits for it to end.
//
// Each playbook has one template, named TemplateName(playbook), created on
// first use and kept, because Semaphore v2.12.17 deletes a template's tasks and
// their logs with the template. The node's key and inventory are registered
// for this run only: the task is started with the run's inventory, which
// replaces the template's placeholder inventory, and both are deleted
// afterwards, inventory first, whether the run succeeded, failed or was
// cancelled. The finished task and its log stay in Semaphore.
//
// The returned error covers failures to register, start or follow the task. A
// task that ran and failed is not an error: its Status says so. Neither is a
// log that cannot be read once the task ended: Output is then empty. The
// result is never nil, so CleanupErrors is visible either way.
func (c *Client) Run(ctx context.Context, spec RunSpec) (result *RunResult, err error) {
	result = &RunResult{Output: []string{}}
	defer func() {
		if err != nil {
			err = errors.New(maskSecret(err.Error(), spec.PrivateKey))
		}
	}()

	if err := validateSpec(&spec); err != nil {
		return result, err
	}

	projectID, templateID, err := c.setup(ctx, spec.Playbook)
	if err != nil {
		return result, err
	}

	name, err := resourceName(spec.Name)
	if err != nil {
		return result, err
	}

	// Cleanups run in reverse: Semaphore refuses to delete a key an inventory
	// uses. Each gets an equal part of the time that is left, so that one
	// Semaphore does not answer leaves time for the next.
	var cleanups []func(context.Context) error
	var end time.Time
	defer func() {
		if end.IsZero() {
			end = time.Now().Add(c.cleanupTimeout)
		}
		for i := len(cleanups) - 1; i >= 0; i-- {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Until(end)/time.Duration(i+1))
			cerr := cleanups[i](cctx)
			cancel()
			if cerr != nil {
				msg := maskSecret(cerr.Error(), spec.PrivateKey)
				result.CleanupErrors = append(result.CleanupErrors, msg)
				log.Warn().Str("run", name).Str("error", msg).Msg("Failed to clean up a Semaphore resource")
			}
		}
	}()

	var keyID int
	lost, err := create(ctx, func(cctx context.Context) (err error) {
		keyID, err = c.CreateSSHKey(cctx, projectID, name, spec.User, spec.PrivateKey)
		return err
	})
	if err == nil || lost {
		cleanups = append(cleanups, func(cctx context.Context) error {
			id, err := c.findLost(cctx, keyID, func() (int, error) { return c.findKey(cctx, projectID, name) })
			if err != nil || id == 0 {
				return err
			}
			return c.DeleteKey(cctx, projectID, id)
		})
	}
	if err != nil {
		return result, err
	}

	var inventoryID int
	lost, err = create(ctx, func(cctx context.Context) (err error) {
		inventoryID, err = c.CreateInventory(cctx, projectID, name, inventoryText(spec), keyID)
		return err
	})
	if err == nil || lost {
		cleanups = append(cleanups, func(cctx context.Context) error {
			id, err := c.findLost(cctx, inventoryID, func() (int, error) { return c.findInventory(cctx, projectID, name) })
			if err != nil || id == 0 {
				return err
			}
			return c.DeleteInventory(cctx, projectID, id)
		})
	}
	if err != nil {
		return result, err
	}

	var task *Task
	lost, err = create(ctx, func(cctx context.Context) (err error) {
		task, err = c.StartTask(cctx, projectID, templateID, inventoryID, spec.ExtraVars)
		return err
	})
	if err != nil {
		if lost {
			cleanups = append(cleanups, func(cctx context.Context) error {
				id, err := c.findLost(cctx, 0, func() (int, error) { return c.findTask(cctx, projectID, inventoryID) })
				if err != nil || id == 0 {
					return err
				}
				result.TaskID, result.TaskURL = id, c.TaskURL(projectID, id)
				c.stop(cctx, projectID, result)
				return nil
			})
		}
		return result, err
	}
	result.TaskID = task.ID
	result.TaskURL = c.TaskURL(projectID, task.ID)
	result.Status = task.Status
	log.Info().Str("run", name).Int("task", task.ID).Str("playbook", spec.Playbook).Msg("Started Semaphore task")
	report := func(withOutput bool) {
		if spec.Progress == nil || IsFinished(result.Status) {
			return
		}
		p := RunProgress{TaskID: result.TaskID, TaskURL: result.TaskURL, Status: result.Status}
		if withOutput {
			if lines, err := c.TaskOutput(ctx, projectID, result.TaskID); err == nil {
				p.Output = outputLines(lines, spec.PrivateKey)
			}
		}
		spec.Progress(p)
	}
	report(false)

	waitErr := c.wait(ctx, projectID, result, func() { report(true) })
	end = time.Now().Add(c.cleanupTimeout)
	cctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), end.Add(-c.cleanupReserve))
	defer cancel()
	if waitErr != nil {
		// The task is stopped rather than left running with an inventory and a
		// key that are about to be deleted.
		c.stop(cctx, projectID, result)
	}
	lines, outErr := c.settledOutput(cctx, projectID, task.ID)
	if outErr == nil {
		result.Output = outputLines(lines, spec.PrivateKey)
	} else {
		log.Warn().Str("run", name).Int("task", task.ID).
			Str("error", maskSecret(outErr.Error(), spec.PrivateKey)).Msg("Failed to read the log of an ended Semaphore task")
	}
	log.Info().Str("run", name).Int("task", task.ID).Str("status", result.Status).Msg("Semaphore task ended")

	return result, waitErr
}

// create makes one call that leaves something in Semaphore, apart from the
// cancellation of ctx. It makes none once ctx is done. lost says that the call
// failed without telling whether Semaphore did what it asked for.
func create(ctx context.Context, call func(context.Context) error) (lost bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()
	if err := call(cctx); err != nil {
		code := StatusCode(err)
		return code < 400 || code >= 500, err
	}
	return false, nil
}

// findLost returns id when it is known, and otherwise what find gives, asked
// up to findTries times. 0 means there is none.
func (c *Client) findLost(ctx context.Context, id int, find func() (int, error)) (int, error) {
	if id != 0 {
		return id, nil
	}
	var err error
	for i := 0; i < findTries; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return 0, err
			case <-time.After(c.shortInterval()):
			}
		}
		if id, err = find(); id != 0 {
			return id, nil
		}
	}
	return 0, err
}

// shortInterval is the poll interval, at most a second.
func (c *Client) shortInterval() time.Duration {
	if c.pollInterval <= 0 || c.pollInterval > time.Second {
		return time.Second
	}
	return c.pollInterval
}

// TaskURL is the page of a task in the Semaphore web UI, or empty when no UI
// URL is configured.
//
// The v2.12.17 web UI routes in history mode, and its root component opens the
// log of task t over whatever project page is shown when the query holds t, so
// the history page of the project with ?t=<task> shows the task.
func (c *Client) TaskURL(projectID, taskID int) string {
	if c.uiURL == "" || projectID <= 0 || taskID <= 0 {
		return ""
	}
	return fmt.Sprintf("%s/project/%d/history?t=%d", c.uiURL, projectID, taskID)
}

// TemplateName is the name of the template that runs playbook: "aiapp-" and
// the playbook path without its extension, for example aiapp-compose-up.
func TemplateName(playbook string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(playbook, ".yml"), ".yaml")
	return "aiapp-" + strings.Trim(namePattern.ReplaceAllString(base, "-"), "-")
}

// setup finds or creates the project, its playbook repository, the empty
// environment, the placeholder inventory and the template of playbook, and
// returns the project and template IDs.
func (c *Client) setup(ctx context.Context, playbook string) (projectID, templateID int, err error) {
	c.setupMu.Lock()
	defer c.setupMu.Unlock()

	projectID, err = c.EnsureProject(ctx, c.project)
	if err != nil {
		return 0, 0, err
	}
	repositoryID, err := c.EnsureRepository(ctx, projectID, RepositoryName, c.playbookDir)
	if err != nil {
		return 0, 0, err
	}
	environmentID, err := c.EnsureEnvironment(ctx, projectID, EnvironmentName)
	if err != nil {
		return 0, 0, err
	}
	noneKeyID, err := c.EnsureNoneKey(ctx, projectID)
	if err != nil {
		return 0, 0, err
	}
	placeholderID, err := c.EnsureInventory(ctx, projectID, PlaceholderInventoryName, "", noneKeyID)
	if err != nil {
		return 0, 0, err
	}
	templateID, err = c.EnsureTemplate(ctx, projectID, Template{
		Name: TemplateName(playbook), Playbook: playbook,
		InventoryID: placeholderID, RepositoryID: repositoryID, EnvironmentID: environmentID,
	})
	if err != nil {
		return 0, 0, err
	}
	return projectID, templateID, nil
}

// wait polls the task until it ends, the run times out, ctx is done or
// maxPollFailures status checks in a row failed. checked is called after every
// status check that was answered.
func (c *Client) wait(ctx context.Context, projectID int, result *RunResult, checked func()) error {
	interval := c.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	// The attempt cap backs up the deadline, so that a clock that does not
	// advance cannot keep the loop alive.
	maxPolls := int(timeout/interval) + 2

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	failures := 0
	for i := 0; i < maxPolls; i++ {
		if IsFinished(result.Status) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("semaphore task %d: %w", result.TaskID, ctx.Err())
		case <-deadline.C:
			return fmt.Errorf("semaphore task %d did not end within %s (last status %q)", result.TaskID, timeout, result.Status)
		case <-ticker.C:
		}
		task, err := c.GetTask(ctx, projectID, result.TaskID)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("semaphore task %d: %w", result.TaskID, ctx.Err())
			}
			failures++
			if failures >= maxPollFailures {
				return fmt.Errorf("semaphore task %d: %d consecutive status checks failed: %w", result.TaskID, failures, err)
			}
			log.Warn().Int("task", result.TaskID).Int("failures", failures).Str("error", err.Error()).
				Msg("Failed to check a Semaphore task, asking again")
			continue
		}
		failures = 0
		result.Status = task.Status
		if checked != nil {
			checked()
		}
	}
	if IsFinished(result.Status) {
		return nil
	}
	return fmt.Errorf("semaphore task %d did not end within %d status checks (last status %q)", result.TaskID, maxPolls, result.Status)
}

// settledOutput reads the log of an ended task until two reads a poll apart
// return the same number of lines.
//
// Semaphore v2.12.17 stores log lines after the task status, not before it:
// a compose-up task whose last step printed about 2000 lines answered
// success with 186 of them stored, and the rest arrived within the second. A
// read that fails is made again within the same bound; the error is returned
// only when none was answered.
func (c *Client) settledOutput(ctx context.Context, projectID, taskID int) ([]OutputLine, error) {
	lines, err := c.TaskOutput(ctx, projectID, taskID)
	read := err == nil
	interval := c.shortInterval()
	for i := 0; i < outputPolls; i++ {
		select {
		case <-ctx.Done():
			return lines, err
		case <-time.After(interval):
		}
		next, nextErr := c.TaskOutput(ctx, projectID, taskID)
		if nextErr != nil {
			if !read {
				err = nextErr
			}
			continue
		}
		if read && len(next) == len(lines) {
			return next, nil
		}
		lines, read, err = next, true, nil
	}
	return lines, err
}

// stop asks Semaphore to stop the task, again while that fails, and waits a
// bounded while for it to end.
func (c *Client) stop(ctx context.Context, projectID int, result *RunResult) {
	if IsFinished(result.Status) {
		return
	}
	interval := c.shortInterval()
	stopping := false
	for i := 0; i < stopPolls; i++ {
		if !stopping {
			err := c.StopTask(ctx, projectID, result.TaskID)
			if stopping = err == nil; !stopping {
				log.Warn().Int("task", result.TaskID).Err(err).Msg("Failed to stop Semaphore task")
			}
		}
		task, err := c.GetTask(ctx, projectID, result.TaskID)
		if err == nil {
			result.Status = task.Status
			if IsFinished(task.Status) {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func validateSpec(spec *RunSpec) error {
	if !hostPattern.MatchString(spec.Host) {
		return fmt.Errorf("invalid host %q", spec.Host)
	}
	if spec.Port == 0 {
		spec.Port = 22
	}
	if spec.Port < 1 || spec.Port > 65535 {
		return fmt.Errorf("invalid ssh port %d", spec.Port)
	}
	if !userPattern.MatchString(spec.User) {
		return fmt.Errorf("invalid ssh user %q", spec.User)
	}
	if err := CheckPrivateKey(spec.PrivateKey); err != nil {
		return err
	}
	if !playbookPattern.MatchString(spec.Playbook) || strings.Contains(spec.Playbook, "..") {
		return fmt.Errorf("invalid playbook %q", spec.Playbook)
	}
	return nil
}

// CheckPrivateKey reports why key is not a PEM private key block.
//
// Semaphore v2.12.17 does not refuse a malformed key when it is registered:
// the task that uses it makes the whole Semaphore process panic ("close of nil
// channel" in pkg/ssh/agent.go) and exit. A key is therefore checked here and
// never sent unless it decodes.
func CheckPrivateKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("no private key")
	}
	block, _ := pem.Decode([]byte(strings.TrimSpace(key)))
	if block == nil {
		return errors.New("the private key is not a PEM block")
	}
	if !strings.HasSuffix(block.Type, "PRIVATE KEY") {
		return fmt.Errorf("the PEM block is a %q, not a private key", block.Type)
	}
	return nil
}

// inventoryText is the static inventory of one node. Host key checking is off
// because the nodes are freshly created and their host keys are not known in
// advance; the key and the inventory live only for this run.
func inventoryText(spec RunSpec) string {
	return fmt.Sprintf("node ansible_host=%s ansible_port=%d ansible_user=%s ansible_python_interpreter=auto_silent "+
		"ansible_ssh_common_args='-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null'\n",
		spec.Host, spec.Port, spec.User)
}

// resourceName builds "aiapp-<label>-<random>" from a caller label.
func resourceName(label string) (string, error) {
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", fmt.Errorf("failed to generate a resource name: %w", err)
	}
	label = strings.Trim(namePattern.ReplaceAllString(label, "-"), "-")
	if label == "" {
		label = "run"
	}
	if len(label) > maxNameLength {
		label = label[:maxNameLength]
	}
	return "aiapp-" + label + "-" + hex.EncodeToString(suffix), nil
}

// outputLines flattens the task log into lines without colour codes, with the
// private key masked out.
func outputLines(entries []OutputLine, secret string) []string {
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		text := ansiPattern.ReplaceAllString(strings.TrimRight(e.Output, "\r\n"), "")
		text = maskSecret(text, secret)
		lines = append(lines, strings.Split(text, "\n")...)
	}
	return lines
}

// maskSecret removes secret from text, whole and line by line, so that a key
// quoted in part or with different line breaks is still removed. Lines shorter
// than 16 characters, such as the PEM armour, are left alone.
func maskSecret(text, secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" || text == "" {
		return text
	}
	text = strings.ReplaceAll(text, secret, redactedText)
	for _, line := range strings.Split(secret, "\n") {
		line = strings.TrimSpace(line)
		if len(line) < 16 || strings.HasPrefix(line, "-----") {
			continue
		}
		text = strings.ReplaceAll(text, line, redactedText)
	}
	return text
}
