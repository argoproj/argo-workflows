package common

import (
	"fmt"
	"strings"
)

// StepTaskName is the task name of a step within a Steps template:
// "[<group index>].<step name>". The group index is what orders the groups.
func StepTaskName(groupIndex int, stepName string) string {
	return fmt.Sprintf("[%d].%s", groupIndex, stepName)
}

// TaskNodeName is the node name of a task within a DAG/Steps boundary: DAG
// tasks are "<boundary>.<task>", Steps tasks (already named "[i].<step>") are
// "<boundary>[i].<step>". It is the single definition of the convention: the
// controller creates nodes with it and looks them up with it, and argo retry
// and argo resubmit find a node's step or task with it.
func TaskNodeName(boundaryName, taskName string) string {
	if strings.HasPrefix(taskName, "[") {
		return boundaryName + taskName
	}
	return boundaryName + "." + taskName
}
