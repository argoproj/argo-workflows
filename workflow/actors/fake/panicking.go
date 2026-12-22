package fake

import (
	"context"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// Panicking is a runtime whose Start panics.
type Panicking struct{ actors.Runtime }

func (Panicking) Start(context.Context, actors.StartRequest) (actors.StartResult, error) {
	panic("a bug in the runtime")
}
