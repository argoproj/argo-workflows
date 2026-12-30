package packer

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/file"
)

const envVarName = "MAX_WORKFLOW_SIZE"

func getMaxWorkflowSize() int {
	s, _ := strconv.Atoi(os.Getenv(envVarName))
	if s == 0 {
		s = 1024 * 1024
	}
	return s
}

func SetMaxWorkflowSize(s int) func() {
	_ = os.Setenv(envVarName, strconv.Itoa(s))
	return func() { _ = os.Unsetenv(envVarName) }
}

func DecompressWorkflow(ctx context.Context, wf *wfv1.Workflow) error {
	if len(wf.Status.Nodes) == 0 && wf.Status.CompressedNodes != "" {
		nodeContent, err := file.DecodeDecompressString(ctx, wf.Status.CompressedNodes)
		if err != nil {
			return err
		}
		err = json.Unmarshal([]byte(nodeContent), &wf.Status.Nodes)
		wf.Status.CompressedNodes = ""
		return err
	}
	return nil
}

// errSizeLimitExceeded is returned by sizeCounter.Write to stop a marshal
// once the output has passed the counter's limit.
var errSizeLimitExceeded = errors.New("json size limit exceeded")

// sizeCounter is an io.Writer that only counts the bytes written to it.
// With a non-negative limit, the write that takes the count past it fails,
// so that a marshal into it stops early.
type sizeCounter struct {
	n     int
	limit int
}

func (c *sizeCounter) Write(p []byte) (int, error) {
	c.n += len(p)
	if c.exceeded() {
		return len(p), errSizeLimitExceeded
	}
	return len(p), nil
}

func (c *sizeCounter) exceeded() bool {
	return c.limit >= 0 && c.n > c.limit
}

// jsonSize returns len(json.Marshal(v)) without holding the JSON in memory.
// With a non-negative limit it stops once the size is past limit, and then
// returns a size that is greater than limit but not the full size.
func jsonSize(v any, limit int) (int, error) {
	c := &sizeCounter{limit: limit}
	// json.DefaultOptionsV1 makes the output identical to json.Marshal's.
	err := jsonv2.MarshalWrite(c, v, json.DefaultOptionsV1())
	// The counter records that the limit was passed: under v1 error
	// semantics the marshal error does not reliably wrap the writer's.
	if c.exceeded() {
		return c.n, nil
	}
	return c.n, err
}

// getSize returns the size of the workflow as JSON.
func getSize(wf *wfv1.Workflow) (int, error) {
	return jsonSize(wf, -1)
}

func IsLargeWorkflow(wf *wfv1.Workflow) (bool, error) {
	maxSize := getMaxWorkflowSize()
	size, err := jsonSize(wf, maxSize)
	return size > maxSize, err
}

const tooLarge = "workflow is longer than maximum allowed size."

func IsTooLargeError(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), tooLarge)
}

func CompressWorkflowIfNeeded(ctx context.Context, wf *wfv1.Workflow) error {
	large, err := IsLargeWorkflow(wf)
	if err != nil {
		return err
	}
	if !large {
		return nil
	}
	return compressWorkflow(ctx, wf)
}

func compressWorkflow(ctx context.Context, wf *wfv1.Workflow) error {
	nodes := wf.Status.Nodes
	nodeContent, err := json.Marshal(nodes)
	if err != nil {
		return err
	}
	wf.Status.CompressedNodes = file.CompressEncodeString(ctx, string(nodeContent))
	wf.Status.Nodes = nil
	// still too large? Count the full size, which the error reports, rather
	// than stopping at the limit and counting again.
	compressedSize, err := getSize(wf)
	if err != nil {
		wf.Status.CompressedNodes = ""
		wf.Status.Nodes = nodes
		return err
	}
	if maxSize := getMaxWorkflowSize(); compressedSize > maxSize {
		wf.Status.CompressedNodes = ""
		wf.Status.Nodes = nodes
		return fmt.Errorf("%s compressed size %d > maxSize %d", tooLarge, compressedSize, maxSize)
	}
	return nil
}
