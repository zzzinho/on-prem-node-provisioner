package crdvalidation

import (
	"context"
	"slices"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/common"
	"sigs.k8s.io/yaml"
)

// updateErrors returns the field paths the API server rejects when an object
// stored as old is updated to new. ratcheting stands for the
// CRDValidationRatcheting gate: beta and on by default from Kubernetes 1.30,
// off in 1.29 and earlier. A status update runs spec through the CEL rules only,
// because the schema checks of the status subresource cover status alone;
// specSchema is false for it.
func (c *crd) updateErrors(t *testing.T, newManifest, oldManifest string, ratcheting, specSchema bool) []string {
	t.Helper()
	decode := func(m string) map[string]any {
		raw, err := yaml.YAMLToJSON([]byte(m))
		if err != nil {
			t.Fatal(err)
		}
		obj := map[string]any{}
		if err := utiljson.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		structuraldefaulting.Default(obj, c.structural)
		return obj
	}
	newObj, oldObj := decode(newManifest), decode(oldManifest)

	var celOptions []cel.Option
	var options []apiservervalidation.ValidationOption
	if ratcheting {
		correlated := common.NewCorrelatedObject(newObj, oldObj, &model.Structural{Structural: c.structural})
		celOptions = append(celOptions, cel.WithRatcheting(correlated))
		options = append(options, apiservervalidation.WithRatcheting(correlated))
	}
	var errs field.ErrorList
	if specSchema && ratcheting {
		errs = apiservervalidation.ValidateCustomResourceUpdate(nil, newObj, oldObj, c.openapi, options...)
	} else if specSchema {
		errs = apiservervalidation.ValidateCustomResource(nil, newObj, c.openapi)
	}
	celErrs, _ := c.cel.Validate(context.Background(), nil, c.structural, newObj, oldObj, celconfig.RuntimeCELCostBudget, celOptions...)
	return fieldPaths(append(errs, celErrs...))
}

// TestStoredObjectsThatBreakTheNewRules records what the API server does with an
// object saved before a rule existed. The controller updates annotations on
// Machines and the status of both kinds, so a rule that failed those updates
// would stop the state machine.
func TestStoredObjectsThatBreakTheNewRules(t *testing.T) {
	machine := loadCRD(t, "onp.zzzinho.github.io_machines.yaml")
	pool := loadCRD(t, "onp.zzzinho.github.io_nodepools.yaml")

	withAnnotation := func(m string) string {
		return strings.Replace(m, "metadata:\n", "metadata:\n  annotations: {onp.zzzinho.github.io/drain-now: \"true\"}\n", 1)
	}
	withStatus := func(m string) string { return m + "status: {totalMachines: 1}\n" }

	crossedPool := manifest("NodePool", poolBase+"minNodes: 3\nmaxNodes: 2")
	noWoLBlock := manifest("Machine", "nodeName: worker-1\npower: {provider: wol}")
	mixedMAC := manifest("Machine", "nodeName: worker-1\npower: {provider: wol, wol: {macAddress: \"aa:bb-cc:dd-ee:ff\"}}")

	tests := []struct {
		name           string
		crd            *crd
		stored, update string
		specSchema     bool
		// want is what is rejected with ratcheting (Kubernetes 1.30 and later),
		// wantOld without it (1.29 and earlier).
		want, wantOld []string
	}{
		{name: "status 갱신은 spec 이 그대로이면 CEL 규칙을 어겨도 통과한다 (1.30 이상)",
			crd: pool, stored: crossedPool, update: withStatus(crossedPool),
			want: nil, wantOld: []string{"spec"}},
		{name: "annotation 만 바꾸는 갱신은 spec 이 그대로이면 통과한다 (1.30 이상)",
			crd: machine, stored: noWoLBlock, update: withAnnotation(noWoLBlock), specSchema: true,
			want: nil, wantOld: []string{"spec.power"}},
		{name: "spec 을 고치는 갱신은 규칙을 어긴 채로는 거부한다",
			crd: pool, stored: crossedPool, update: crossedPool + "  drain: {force: true}\n", specSchema: true,
			want: []string{"spec"}, wantOld: []string{"spec"}},
		{name: "스키마 패턴을 어긴 필드가 그대로이면 다른 필드를 고쳐도 통과한다 (1.30 이상)",
			crd: machine, stored: mixedMAC, specSchema: true,
			update: strings.Replace(mixedMAC, "nodeName: worker-1", "nodeName: worker-1\n  capacity: {cpu: \"8\"}", 1),
			want:   nil, wantOld: []string{"spec.power.wol.macAddress"}},
		{name: "스키마 패턴을 어긴 필드를 고치고도 여전히 어기면 거부한다",
			crd: machine, stored: mixedMAC, specSchema: true,
			update: strings.Replace(mixedMAC, "aa:bb-cc:dd-ee:ff", "aa:bb-cc:dd-ee:00", 1),
			want:   []string{"spec.power.wol.macAddress"}, wantOld: []string{"spec.power.wol.macAddress"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.crd.updateErrors(t, tc.update, tc.stored, true, tc.specSchema); !slices.Equal(got, tc.want) {
				t.Errorf("with ratcheting: rejected %v, want %v", got, tc.want)
			}
			if got := tc.crd.updateErrors(t, tc.update, tc.stored, false, tc.specSchema); !slices.Equal(got, tc.wantOld) {
				t.Errorf("without ratcheting: rejected %v, want %v", got, tc.wantOld)
			}
		})
	}
}
