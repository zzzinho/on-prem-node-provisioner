package crdvalidation

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// TestExistingObjectsScriptUsesTheSchemaPatterns keeps the regular expressions
// in scripts/check-existing-objects.sh equal to the ones the CRDs enforce, so
// the pre-upgrade check and the API server agree on what is a violation.
func TestExistingObjectsScriptUsesTheSchemaPatterns(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, "scripts", "check-existing-objects.sh"))
	if err != nil {
		t.Fatal(err)
	}
	inScript := func(name string) string {
		m := regexp.MustCompile(`(?m)^` + name + `='(.*)'$`).FindSubmatch(raw)
		if m == nil {
			t.Fatalf("script has no %s='...' line", name)
		}
		return string(m[1])
	}
	machine := loadCRD(t, "onp.io_machines.yaml").v1.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	pool := loadCRD(t, "onp.io_nodepools.yaml").v1.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	wol := machine.Properties["power"].Properties["wol"]

	tests := []struct {
		name, variable, schema string
	}{
		{"consolidateAfter", "DURATION", pool.Properties["disruption"].Properties["consolidateAfter"].Pattern},
		{"cooldown.scaleUp", "DURATION", pool.Properties["cooldown"].Properties["scaleUp"].Pattern},
		{"cooldown.scaleDown", "DURATION", pool.Properties["cooldown"].Properties["scaleDown"].Pattern},
		{"macAddress", "MAC", wol.Properties["macAddress"].Pattern},
		{"broadcastAddress", "BROADCAST", wol.Properties["broadcastAddress"].Pattern},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.schema == "" {
				t.Fatal("the CRD has no pattern for this field")
			}
			if got := inScript(tc.variable); got != tc.schema {
				t.Errorf("script %s = %q, CRD pattern = %q", tc.variable, got, tc.schema)
			}
		})
	}
}
