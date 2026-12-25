// Original to blis-sglang.

package blissglang

import (
	_ "embed"
	"fmt"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/fields"
)

//go:embed fields.json
var fieldsJSON []byte

// Fields is the field list of the release this build models (SGL-3): every configuration field and
// environment variable SGLang reads, with its status. engine.Engine.Fields returns it.
// The list is embedded, so it is parsed once; callers share it and must not change it.
func Fields() (fields.FieldList, error) { return parsedFields() }

var parsedFields = sync.OnceValues(func() (fields.FieldList, error) {
	l, err := fields.Parse(fieldsJSON)
	if err != nil {
		return fields.FieldList{}, fmt.Errorf("fields.json: %w", err)
	}
	return *l, nil
})
