// Package dplb holds the router configuration that models vLLM's internal data-parallel load
// balancer (requests placed by load across DP ranks). It is a leaf package, so a caller that must
// not reach the vLLM engine (cmd/, through `blis score`) can read it without importing
// tools/harness.
package dplb

import _ "embed"

//go:embed vllm-dp-lb.epp.yaml
var config []byte

// File is the name a scenario's router block gives this configuration.
const File = "vllm-dp-lb.epp.yaml"

// Config returns a copy of the configuration.
func Config() []byte { return append([]byte(nil), config...) }
