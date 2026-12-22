package template

import (
	"fmt"
	"regexp"
	"strings"
)

const PlaceholderPrefix = "__argo__internal__placeholder-"

// PlaceholderFragmentRegex matches a placeholder token inside a larger string,
// for example the task name "run-__argo__internal__placeholder-12". Names are
// substituted before they reach the controller, so both the validator and the
// depends parser have to see through these tokens.
var PlaceholderFragmentRegex = regexp.MustCompile(regexp.QuoteMeta(PlaceholderPrefix) + `\d+`)

// NewPlaceholder generates an internal Argo placeholder string for the given index.
func NewPlaceholder(index int) string {
	return fmt.Sprintf("%s%d", PlaceholderPrefix, index)
}

// IsPlaceholder reports whether s is an internal Argo placeholder value.
func IsPlaceholder(s string) bool {
	return strings.HasPrefix(s, PlaceholderPrefix)
}
