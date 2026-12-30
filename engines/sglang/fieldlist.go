// Original to blis-sglang.

package blissglang

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/fields"
)

// fieldsGz is fields.json committed gzip-compressed, so the module stays under 100 MB (SUB-13).
//
//go:embed fields.json.gz
var fieldsGz []byte

// Fields is the field list of the release this build models (SGL-3): every configuration field and
// environment variable SGLang reads, with its status. engine.Engine.Fields returns it.
// The list is embedded, so it is parsed once; callers share it and must not change it.
func Fields() (fields.FieldList, error) { return parsedFields() }

var parsedFields = sync.OnceValues(func() (fields.FieldList, error) {
	z, err := gzip.NewReader(bytes.NewReader(fieldsGz))
	if err != nil {
		return fields.FieldList{}, fmt.Errorf("fields.json.gz: %w", err)
	}
	raw, err := io.ReadAll(z)
	if err != nil {
		return fields.FieldList{}, fmt.Errorf("fields.json.gz: %w", err)
	}
	l, err := fields.Parse(raw)
	if err != nil {
		return fields.FieldList{}, fmt.Errorf("fields.json: %w", err)
	}
	return *l, nil
})
