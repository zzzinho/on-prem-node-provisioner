package crdvalidation

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// scriptRejects reports whether scripts/check-existing-objects.sh finds a
// violation in a cluster holding only this object. A kubectl on PATH that
// prints the object stands in for the cluster.
func scriptRejects(t *testing.T, kind, manifest string) bool {
	t.Helper()
	obj, err := yaml.YAMLToJSON([]byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("kubectl", "#!/bin/sh\ncat \"$(dirname \"$0\")/$2.json\"\n", 0o755)
	write("nodepools.json", `{"items":[]}`, 0o644)
	write("machines.json", `{"items":[]}`, 0o644)
	write(strings.ToLower(kind)+"s.json", `{"items":[`+string(obj)+`]}`, 0o644)

	cmd := exec.Command(filepath.Join(repoRoot, "scripts", "check-existing-objects.sh"))
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return false
	case errors.As(err, &exit) && exit.ExitCode() == 1 && strings.Contains(string(out), strings.ToLower(kind)+"/test: "):
		return true
	default:
		t.Fatalf("script failed without a verdict: %v\n%s", err, out)
		return false
	}
}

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
	machine := loadCRD(t, "onp.zzzinho.github.io_machines.yaml").v1.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	pool := loadCRD(t, "onp.zzzinho.github.io_nodepools.yaml").v1.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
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
