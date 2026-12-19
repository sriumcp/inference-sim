package deployment

import (
	"bytes"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func decodePricing(t *testing.T, src string) (*Deployment, error) {
	t.Helper()
	var d Deployment
	dec := yaml.NewDecoder(strings.NewReader(src))
	dec.KnownFields(true)
	err := dec.Decode(&d)
	return &d, err
}

// The pricing block (DESIGN_R4 D4): absent means today's core, and the deployment marshals
// without the key, so a Result that embeds it is unchanged; stated, it is parsed strictly and
// recorded.
func TestPricingBlock(t *testing.T) {
	base := "kind: Deployment\nname: d\npools: []\n"
	d, err := decodePricing(t, base)
	if err != nil {
		t.Fatal(err)
	}
	if d.PricingCore() != PricingStandard || d.Pricing != nil {
		t.Fatalf("absent block: core %q, block %+v", d.PricingCore(), d.Pricing)
	}
	out, err := yaml.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("pricing")) {
		t.Fatalf("an absent block is written:\n%s", out)
	}
	for _, core := range PricingCores() {
		d, err := decodePricing(t, base+"pricing: {core: "+string(core)+"}\n")
		if err != nil || d.PricingCore() != core {
			t.Fatalf("%s: %v, %q", core, err, d.PricingCore())
		}
		out, _ := yaml.Marshal(d)
		if !bytes.Contains(out, []byte("core: "+string(core))) {
			t.Fatalf("%s is not recorded:\n%s", core, out)
		}
	}
	for src, want := range map[string]string{
		"pricing: {}\n":                       "core is required",
		"pricing: {core: fast}\n":             `core "fast" is not one of standard, layered`,
		"pricing: {core: layered, mode: x}\n": "mode",
		"pricing: layered\n":                  "cannot unmarshal",
	} {
		if _, err := decodePricing(t, base+src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want an error naming %q", src, err, want)
		}
	}
}
