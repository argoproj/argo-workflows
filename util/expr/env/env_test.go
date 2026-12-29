package env

import (
	"testing"

	sprig "github.com/Masterminds/sprig/v3"
	"github.com/stretchr/testify/assert"
)

func TestGetFuncMapNoEnvironmentOrNetworkFunctions(t *testing.T) {
	sprigFuncs, ok := GetFuncMap(map[string]any{})["sprig"].(map[string]any)
	assert.True(t, ok)
	for _, name := range []string{"env", "expandenv", "getHostByName"} {
		t.Run(name, func(t *testing.T) {
			assert.NotContains(t, sprigFuncs, name)
		})
	}
}

// sprig lists the functions that are not hermetic. Apart from the clock and random ones allowed here,
// all of them read the environment or the network, so a function sprig adds to that list must be
// removed in env.go, or allowed here once it is known to be harmless.
func TestSprigNonHermeticFunctionsAreRemoved(t *testing.T) {
	allowed := map[string]bool{
		"date": true, "date_in_zone": true, "date_modify": true, "now": true, "htmlDate": true, "htmlDateInZone": true, "dateInZone": true, "dateModify": true,
		"randAlphaNum": true, "randAlpha": true, "randAscii": true, "randNumeric": true, "randBytes": true, "uuidv4": true,
	}
	hermetic := sprig.HermeticTxtFuncMap()
	for name := range sprig.TxtFuncMap() {
		if _, ok := hermetic[name]; ok {
			continue
		}
		_, present := sprigFuncMap[name]
		assert.Equal(t, allowed[name], present, name)
	}
}
