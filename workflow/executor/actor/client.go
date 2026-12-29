package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/executor"
)

// pollMargin is how much longer than a long poll's wait the executor waits
// for argo-agent's answer.
const pollMargin = 10 * time.Second

// requestTimeout is how long the executor waits for argo-agent's answer to
// any request but a long poll, so one that never comes can't hold up the
// actor. A variable, so tests can shorten it.
var requestTimeout = 30 * time.Second

// Client calls the workflow's argo-agent.
type Client struct {
	// AgentURL is argo-agent's base URL, with actors.AgentKeyPlaceholder for the
	// agent key.
	AgentURL string
	// NameFile holds the actor's name, which gives the agent key. It is read
	// for every request: a forked or reverted actor keeps another actor's
	// memory, so a name read once could be another actor's.
	NameFile string
}

// nextTask long-polls for the actor's next task, for up to pollWait. It
// returns nil if argo-agent had none.
func (c *Client) nextTask(ctx context.Context) (*Task, error) {
	var task Task
	status, err := c.do(ctx, http.MethodGet, TaskPath, pollWait, nil, &task)
	if err != nil || status == http.StatusNoContent {
		return nil, err
	}
	return &task, nil
}

// interrupted long-polls, for up to wait, whether the task nodeID was
// interrupted.
func (c *Client) interrupted(ctx context.Context, nodeID string, wait time.Duration) (bool, error) {
	status, err := c.do(ctx, http.MethodGet, taskPath(ControlPath, nodeID), wait, nil, nil)
	if status == http.StatusNotFound || status == http.StatusGone {
		return true, nil
	}
	return false, err
}

// errUnstorable is a result refused because it can never be stored, however
// often it is sent.
var errUnstorable = errors.New("the result can't be stored")

// errRefused is a result refused because its task is over, or another actor's.
var errRefused = errors.New("the task takes no result")

// writeResult writes the task's final result. It fails with errUnstorable if
// sending the same result again can't succeed, and with errRefused if it can't
// unless the task is offered again.
func (c *Client) writeResult(ctx context.Context, nodeID string, result wfv1.NodeResult) error {
	status, err := c.do(ctx, http.MethodPut, taskPath(ResultPath, nodeID), 0, ResultRequest{Result: result}, nil)
	if status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity {
		return fmt.Errorf("%w: %w", errUnstorable, err)
	}
	if status == http.StatusConflict {
		return fmt.Errorf("%w: %w", errRefused, err)
	}
	return err
}

// unstorableReason is what a task's message says when its result can't be
// stored.
const unstorableReason = "the step's result can't be stored: its outputs are too large or not valid for a Kubernetes object; save large outputs as artifacts, not parameters"

// maxKeptMessageBytes bounds what unstorableResult keeps of a result's
// message.
const maxKeptMessageBytes = 512

// unstorableResult is the short result that completes a task in place of
// result, which can never be stored. It keeps how the task itself ended:
// Failed if it failed, else Error, the start of its message, before
// unstorableReason, its exit code and its progress, but no other output.
func unstorableResult(result wfv1.NodeResult) wfv1.NodeResult {
	short := wfv1.NodeResult{Phase: wfv1.NodeError, Message: unstorableReason, Progress: result.Progress}
	if result.Phase == wfv1.NodeFailed {
		short.Phase = wfv1.NodeFailed
	}
	if kept := result.Message; kept != "" {
		if len(kept) > maxKeptMessageBytes {
			kept = strings.ToValidUTF8(kept[:maxKeptMessageBytes], "") + "..."
		}
		short.Message = kept + "; " + unstorableReason
	}
	if result.Outputs != nil && result.Outputs.ExitCode != nil {
		short.Outputs = &wfv1.Outputs{ExitCode: result.Outputs.ExitCode}
	}
	return short
}

func (c *Client) progress(ctx context.Context, nodeID string, progress wfv1.Progress) error {
	_, err := c.do(ctx, http.MethodPut, taskPath(ProgressPath, nodeID), 0, ProgressRequest{Progress: progress}, nil)
	return err
}

func taskPath(pattern, nodeID string) string {
	return strings.ReplaceAll(pattern, NodeIDPlaceholder, url.PathEscape(nodeID))
}

// baseURL is AgentURL with the agent key filled in.
func (c *Client) baseURL() (string, error) {
	data, err := os.ReadFile(c.NameFile)
	if err != nil {
		return "", fmt.Errorf("failed to read the actor's name: %w", err)
	}
	name := strings.TrimSpace(string(data))
	key, _, ok := strings.Cut(name, "-")
	if !ok || key == "" {
		return "", fmt.Errorf("actor name %q has no agent key: it must be <agent key>-<suffix>", name)
	}
	return strings.ReplaceAll(c.AgentURL, actors.AgentKeyPlaceholder, key), nil
}

// do sends a request with the protocol's headers, and body as JSON if
// set, and decodes a 200 OK answer into out if set. A wait above zero makes
// it a long poll. It returns the answer's status with an error for any
// status but 2xx, transient (util/errors.IsTransientErr) when trying again
// may succeed: a failed connection, no answer in time, 429 Too Many Requests
// or any 5xx.
func (c *Client) do(ctx context.Context, method, path string, wait time.Duration, body, out any) (int, error) {
	base, err := c.baseURL()
	if err != nil {
		return 0, err
	}
	u, err := url.Parse(strings.TrimSuffix(base, "/") + path)
	if err != nil {
		return 0, err
	}
	timeout := requestTimeout
	if wait > 0 {
		u.RawQuery = url.Values{WaitParam: {wait.String()}}.Encode()
		timeout = wait + pollMargin
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		data, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			return 0, marshalErr
		}
		// Refused here as argo-agent would: it stops reading such a request,
		// which can break the connection before its answer is read.
		if len(data) > MaxBodyBytes {
			return http.StatusRequestEntityTooLarge, fmt.Errorf("%s %s: the request is %d bytes, more than argo-agent's limit of %d", method, path, len(data), MaxBodyBytes)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, u.String(), reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set(ProtocolHeader, ProtocolVersion)
	req.Header.Set("Authorization", PlaceholderAuthorization)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, err
		}
		return 0, fmt.Errorf("%s %s: %w", method, path, errorsutil.NewErrTransient(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK && out != nil:
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s %s: failed to decode the answer: %w", method, path, err)
		}
		return resp.StatusCode, nil
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return resp.StatusCode, nil
	}
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := fmt.Sprintf("%s %s: argo-agent answered %s: %s", method, path, resp.Status, strings.TrimSpace(string(text)))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return resp.StatusCode, errorsutil.NewErrTransient(msg)
	}
	return resp.StatusCode, errors.New(msg)
}

// taskChannel is one task's executor.ActorChannel: its result, progress
// and interruption through argo-agent. It remembers a result it failed to
// write, so the result can be written again, before the actor asks for its next
// task or if argo-agent offers the task again, rather than the task run twice.
type taskChannel struct {
	client      *Client
	nodeID      string
	interrupted chan struct{}
	stopWatch   func()
	// rewriteStart is when the source first tried to write the result again.
	// Only the source uses it.
	rewriteStart time.Time

	mu sync.Mutex
	// unwritten is the last result WriteResult failed to write, nil once
	// one is written.
	unwritten *wfv1.NodeResult
	// refused is set if argo-agent refused it, so it is written again only if
	// argo-agent offers the task again.
	refused bool
}

var _ executor.ActorChannel = &taskChannel{}

// newTaskChannel returns the channel of the task nodeID, which watches for
// the task's interruption, polling for up to pollWait each time, until ended
// with end.
func (c *Client) newTaskChannel(ctx context.Context, nodeID string) *taskChannel {
	ch := &taskChannel{client: c, nodeID: nodeID, interrupted: make(chan struct{})}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ch.watch(ctx)
	}()
	ch.stopWatch = func() {
		cancel()
		<-done
	}
	return ch
}

// watch closes interrupted once argo-agent says the task was interrupted.
func (ch *taskChannel) watch(ctx context.Context) {
	logger := logging.RequireLoggerFromContext(ctx).WithField("nodeID", ch.nodeID)
	for ctx.Err() == nil {
		interrupted, err := ch.client.interrupted(ctx, ch.nodeID, pollWait)
		switch {
		case interrupted:
			logger.Info(ctx, "argo-agent says the task was interrupted")
			close(ch.interrupted)
			return
		case err != nil && ctx.Err() == nil:
			logger.WithError(err).Warn(ctx, "Failed to watch for the task's interruption")
			sleep(ctx, retryInterval)
		}
	}
}

// end stops watching for the task's interruption.
func (ch *taskChannel) end() { ch.stopWatch() }

// WriteResult writes the task's final result, or a short one that says so in
// its place if it can never be stored.
func (ch *taskChannel) WriteResult(ctx context.Context, result wfv1.NodeResult) error {
	err := ch.client.writeResult(ctx, ch.nodeID, result)
	if errors.Is(err, errUnstorable) {
		logging.RequireLoggerFromContext(ctx).WithField("nodeID", ch.nodeID).WithError(err).Error(ctx, "The task's result can't be stored: ending the task without its outputs")
		result = unstorableResult(result)
		err = ch.client.writeResult(ctx, ch.nodeID, result)
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if err != nil {
		ch.unwritten = result.DeepCopy()
	} else {
		ch.unwritten = nil
	}
	ch.refused = errors.Is(err, errRefused)
	return err
}

func (ch *taskChannel) Progress(ctx context.Context, progress wfv1.Progress) error {
	return ch.client.progress(ctx, ch.nodeID, progress)
}

func (ch *taskChannel) Interrupted() <-chan struct{} { return ch.interrupted }

// unwrittenResult is the last result WriteResult failed to write, or nil, and
// whether argo-agent refused it.
func (ch *taskChannel) unwrittenResult() (*wfv1.NodeResult, bool) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.unwritten, ch.refused
}

// sleep waits for d, or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
