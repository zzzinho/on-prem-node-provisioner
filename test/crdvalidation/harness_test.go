// Package crdvalidation checks the generated CRDs the way the API server does:
// the same structural-schema, OpenAPI and CEL validation code, fed from the
// generated YAML. It lives in its own module so the API server libraries it
// needs stay out of the controller's go.mod.
package crdvalidation

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

const repoRoot = "../.."

var crdDir = filepath.Join(repoRoot, "config", "crd", "bases")

// crd is one generated CRD loaded for validation of custom resources.
type crd struct {
	v1         *apiextensionsv1.CustomResourceDefinition
	structural *structuralschema.Structural
	openapi    apiservervalidation.SchemaValidator
	cel        *cel.Validator
}

func loadCRD(t *testing.T, file string) *crd {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(crdDir, file))
	if err != nil {
		t.Fatal(err)
	}
	v1 := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.UnmarshalStrict(raw, v1); err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	if len(v1.Spec.Versions) != 1 {
		t.Fatalf("%s: want exactly one version, got %d", file, len(v1.Spec.Versions))
	}
	props := &apiextensions.JSONSchemaProps{}
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		v1.Spec.Versions[0].Schema.OpenAPIV3Schema, props, nil); err != nil {
		t.Fatal(err)
	}
	structural, err := structuralschema.NewStructural(props)
	if err != nil {
		t.Fatal(err)
	}
	openapi, _, err := apiservervalidation.NewSchemaValidator(props)
	if err != nil {
		t.Fatal(err)
	}
	return &crd{v1: v1, structural: structural, openapi: openapi, cel: cel.NewValidator(structural, true, celconfig.PerCallLimit)}
}

// validate returns the field paths the API server would reject on create,
// after applying the schema defaults it applies first. Schema and CEL errors
// are both collected so a row cannot pass by tripping a different rule than the
// one it names.
func (c *crd) validate(t *testing.T, manifest string) []string {
	t.Helper()
	// The API server decodes JSON numbers to int64 or float64; yaml.Unmarshal
	// alone would turn every number into a float64.
	raw, err := yaml.YAMLToJSON([]byte(manifest))
	if err != nil {
		t.Fatalf("parse manifest: %v\n%s", err, manifest)
	}
	obj := map[string]any{}
	if err := utiljson.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	structuraldefaulting.Default(obj, c.structural)
	errs := apiservervalidation.ValidateCustomResource(nil, obj, c.openapi)
	celErrs, _ := c.cel.Validate(context.Background(), nil, c.structural, obj, nil, celconfig.RuntimeCELCostBudget)
	return fieldPaths(append(errs, celErrs...))
}

func fieldPaths(errs field.ErrorList) []string {
	seen := map[string]bool{}
	for _, e := range errs {
		seen[e.Field] = true
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// manifest wraps a spec body, given as YAML, into a complete custom resource.
func manifest(kind, spec string) string {
	var b strings.Builder
	b.WriteString("apiVersion: onp.zzzinho.github.io/v1alpha1\nkind: " + kind + "\nmetadata:\n  name: test\nspec:\n")
	for _, line := range strings.Split(strings.TrimSpace(spec), "\n") {
		b.WriteString("  " + line + "\n")
	}
	return b.String()
}

// TestGeneratedCRDsAreAccepted runs the check the API server runs when a CRD is
// applied: structural schema, CEL compilation and the CEL cost limits.
func TestGeneratedCRDsAreAccepted(t *testing.T) {
	for _, file := range []string{"onp.zzzinho.github.io_machines.yaml", "onp.zzzinho.github.io_nodepools.yaml"} {
		t.Run(file, func(t *testing.T) {
			c := loadCRD(t, file)
			v1 := c.v1.DeepCopy()
			apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(v1)
			internal := &apiextensions.CustomResourceDefinition{}
			if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(v1, internal, nil); err != nil {
				t.Fatal(err)
			}
			// The CRD is not created yet, so its status and stored versions are
			// the API server's to fill in.
			for _, e := range apiextensionsvalidation.ValidateCustomResourceDefinition(context.Background(), internal) {
				if !strings.HasPrefix(e.Field, "status") {
					t.Errorf("API server would reject the CRD: %v", e)
				}
			}
		})
	}
}

// manifestsIn returns the Machine and NodePool documents found in the fenced
// yaml blocks of a markdown file, or in a plain YAML file.
func manifestsIn(t *testing.T, path string) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, path))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	var blocks []string
	if strings.HasSuffix(path, ".md") {
		for _, m := range regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllStringSubmatch(text, -1) {
			blocks = append(blocks, m[1])
		}
	} else {
		blocks = []string{text}
	}
	out := map[string][]string{}
	for _, block := range blocks {
		for _, doc := range strings.Split(block, "\n---") {
			var head struct{ APIVersion, Kind string }
			if err := yaml.Unmarshal([]byte(doc), &head); err != nil || head.APIVersion != "onp.zzzinho.github.io/v1alpha1" {
				continue
			}
			out[head.Kind] = append(out[head.Kind], doc)
		}
	}
	return out
}

// TestPublishedExamplesAreAccepted keeps the YAML operators copy from the
// samples and the docs valid against the schema they are applied to.
func TestPublishedExamplesAreAccepted(t *testing.T) {
	crds := map[string]*crd{
		"Machine":  loadCRD(t, "onp.zzzinho.github.io_machines.yaml"),
		"NodePool": loadCRD(t, "onp.zzzinho.github.io_nodepools.yaml"),
	}
	sources := []string{
		"config/samples/onp_v1alpha1_machine.yaml",
		"config/samples/onp_v1alpha1_nodepool.yaml",
		"README.md",
	}
	for _, path := range sources {
		t.Run(path, func(t *testing.T) {
			found := 0
			for kind, docs := range manifestsIn(t, path) {
				for _, doc := range docs {
					found++
					if got := crds[kind].validate(t, doc); len(got) != 0 {
						t.Errorf("%s example rejected at %v:\n%s", kind, got, doc)
					}
				}
			}
			if found == 0 {
				t.Errorf("no Machine or NodePool example found in %s", path)
			}
		})
	}
}
