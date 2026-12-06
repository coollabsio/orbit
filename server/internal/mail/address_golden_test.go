package mail

// The golden file was made by Orbit 0.5.1 (tag v0.5.1); do not regenerate it from Go output. The inputs come
// from testdata/address/gen_inputs.py.

import (
	"encoding/json"
	"os"
	"testing"
)

type addressGolden struct {
	Input     string `json:"input"`
	Local     string `json:"local"`
	Domain    string `json:"domain"`
	BaseLocal string `json:"base_local"`
	Error     string `json:"error"`
}

func TestAddressGolden(t *testing.T) {
	data, err := os.ReadFile("testdata/address/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Addresses []addressGolden `json:"addresses"`
		Domains   []addressGolden `json:"domains"`
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	for _, want := range golden.Addresses {
		var got addressGolden
		got.Input = want.Input
		if address, err := NormalizeAddress(want.Input); err != nil {
			got.Error = err.Error()
		} else {
			got.Local, got.Domain, got.BaseLocal = address.Local, address.Domain, BaseLocal(address.Local)
		}
		if got != want {
			t.Errorf("NormalizeAddress(%q) = %+v, want %+v", want.Input, got, want)
		}
	}
	for _, want := range golden.Domains {
		var got addressGolden
		got.Input = want.Input
		if domain, err := NormalizeDomain(want.Input); err != nil {
			got.Error = err.Error()
		} else {
			got.Domain = domain
		}
		if got != want {
			t.Errorf("NormalizeDomain(%q) = %+v, want %+v", want.Input, got, want)
		}
	}
	t.Logf("%d addresses, %d domains", len(golden.Addresses), len(golden.Domains))
}
