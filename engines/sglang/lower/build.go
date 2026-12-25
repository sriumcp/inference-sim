// Original to blis-sglang.

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// takeBuild removes the build's name from a decoded engine block and returns it.
func takeBuild(args map[string]any) (string, error) {
	v, ok := args[config.BuildKey]
	if !ok {
		return "", nil
	}
	delete(args, config.BuildKey)
	s, ok := v.(string)
	if !ok || s == "" {
		return "", fmt.Errorf("%s must name a release, got %v", config.BuildKey, v)
	}
	return s, nil
}
