package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// actorInput loads one input artifact of an actor's task to its path. The
// steps in an actor share its filesystem, so the path may hold what an
// earlier step, or the actor's image, left there: the artifact replaces it,
// as a pod's mount hides what the image has at its path. The artifact is
// loaded and unpacked in a directory of its own first, so a load that fails
// leaves what is at the path alone, and nothing left by a load that was cut
// short is ever merged into another.
type actorInput struct {
	we   *WorkflowExecutor
	name string
	// declared is the artifact's path as the template declares it.
	declared string
	// target is the artifact's path with the links to its directory
	// resolved. It isn't resolved itself: a link there is replaced, not what
	// it points to.
	target string
	// staging is the directory the artifact is loaded in, beside target, so
	// it can be renamed to it.
	staging string
}

// outerFirst returns the artifacts so that one whose path holds another's
// comes before it: loading it later would remove the other. A pod's runtime
// orders its mounts the same way.
func outerFirst(artifacts wfv1.Artifacts) wfv1.Artifacts {
	depth := func(a wfv1.Artifact) int {
		return strings.Count(filepath.Clean(a.Path), string(filepath.Separator))
	}
	return slices.SortedStableFunc(slices.Values(artifacts), func(a, b wfv1.Artifact) int { return depth(a) - depth(b) })
}

var _ inputTarget = &actorInput{}

// loadActorArtifacts loads an actor's task's input artifacts, each to its
// path in place of what is there (actorInput), outer ones first
// (outerFirst). An actor's command runs in the executor's own filesystem,
// with no volumes to mount an artifact through.
func (we *WorkflowExecutor) loadActorArtifacts(ctx context.Context) error {
	return we.loadInputArtifacts(ctx, "", outerFirst(we.Template.Inputs.Artifacts), we.newActorInput)
}

// newActorInput prepares to load art to its path, unless replacing what is
// there would remove more than an earlier step's files (checkReplaceable).
func (we *WorkflowExecutor) newActorInput(_ context.Context, art wfv1.Artifact) (inputTarget, error) {
	p := filepath.Clean(art.Path)
	if !filepath.IsAbs(p) {
		return nil, fmt.Errorf("input artifact %q: path %s must be absolute in an actor", art.Name, art.Path)
	}
	parent := filepath.Dir(p)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("input artifact %q: failed to create its parent directory %s: %w", art.Name, parent, err)
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, fmt.Errorf("input artifact %q: failed to resolve its parent directory: %w", art.Name, err)
	}
	in := &actorInput{we: we, name: art.Name, declared: art.Path, target: filepath.Join(parent, filepath.Base(p))}
	if err = in.checkReplaceable(); err != nil {
		return nil, fmt.Errorf("input artifact %q: path %s %w", art.Name, art.Path, err)
	}
	if in.staging, err = os.MkdirTemp(parent, ".argo-input-"); err != nil {
		return nil, fmt.Errorf("input artifact %q: failed to create a directory to load it in: %w", art.Name, err)
	}
	return in, nil
}

// checkReplaceable fails if target can't be removed to make way for the
// artifact: it is the root, it overlaps the directories the actor's tasks
// are in, or it holds one of the executor's own files or an input artifact
// already loaded.
func (in *actorInput) checkReplaceable() error {
	if in.target == filepath.Dir(in.target) {
		return errors.New("is the root directory, which an artifact can't replace")
	}
	tasks := resolved(filepath.Dir(in.we.paths.actorTaskRoot()))
	if holds(in.target, tasks) || holds(tasks, in.target) {
		return fmt.Errorf("overlaps the actor's task directories, %s, and is replaced by the artifact", tasks)
	}
	if f := in.we.ownFileIn(in.target); f != "" {
		return fmt.Errorf("holds the actor's executor's own file %s, and is replaced by the artifact", f)
	}
	for name, loaded := range in.we.actorTask.loadedInputs {
		if holds(in.target, loaded) {
			return fmt.Errorf("holds input artifact %q, at %s, and is replaced by the artifact", name, loaded)
		}
	}
	return nil
}

// ownFileIn is one of the executor's own files that is dir or beneath it,
// or "" if none is. The links to dir must be resolved.
func (we *WorkflowExecutor) ownFileIn(dir string) string {
	for _, f := range we.actor.cfg.OwnFiles {
		// As named too: that can be a link inside dir to a file elsewhere.
		if holds(dir, resolved(f)) || holds(dir, filepath.Clean(f)) {
			return f
		}
	}
	return ""
}

// path is the artifact's path as the template declares it.
func (in *actorInput) path() string { return in.declared }

// loadPath is where the artifact is loaded, before place.
func (in *actorInput) loadPath() string { return filepath.Join(in.staging, "artifact") }

// place puts the loaded artifact at target in place of what is there. It
// removes that first, rather than moving it aside: an overlay filesystem
// can't rename a directory that comes from the image.
func (in *actorInput) place() error {
	// Removing the executor's working directory, which a command without a
	// workingDir inherits, would leave it in none: it enters the one that
	// takes its place.
	wd, err := os.Getwd()
	inside := err == nil && holds(in.target, resolved(wd))
	if err := os.RemoveAll(in.target); err != nil {
		return fmt.Errorf("input artifact %q: failed to remove what was at %s: %w", in.name, in.target, err)
	}
	if err := os.Rename(in.loadPath(), in.target); err != nil {
		return fmt.Errorf("input artifact %q: failed to move it to %s: %w", in.name, in.target, err)
	}
	in.we.actorTask.loadedInputs[in.name] = in.target
	if inside {
		if err := os.Chdir(wd); err != nil {
			return fmt.Errorf("input artifact %q: failed to re-enter the actor's working directory %s, which it replaced: %w", in.name, wd, err)
		}
	}
	return nil
}

// discard removes the directory the artifact was loaded in. It is best
// effort: nothing reads what stays there.
func (in *actorInput) discard(ctx context.Context) {
	if err := os.RemoveAll(in.staging); err != nil {
		logging.RequireLoggerFromContext(ctx).WithError(err).WithField("path", in.staging).Warn(ctx, "Failed to remove the directory an input artifact was loaded in")
	}
}

// holds reports whether path is dir or beneath it.
func holds(dir, path string) bool {
	_, ok := common.RelWithin(dir, path)
	return ok
}

// resolved is p with its symbolic links resolved, or p itself if it can't
// be, as when it doesn't exist.
func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
