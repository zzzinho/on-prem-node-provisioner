package crdvalidation

import (
	"encoding/json"
	"net"
	"net/netip"
	"testing"
	"time"

	celgo "github.com/google/cel-go/cel"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apiserver/pkg/cel/environment"
)

// oldestCELKubernetes is the first Kubernetes release that enforces CRD
// x-kubernetes-validations rules by default (beta in 1.25, GA in 1.29).
var oldestCELKubernetes = version.MajorMinor(1, 25)

func collectRules(props *apiextensionsv1.JSONSchemaProps, rules *[]string) {
	if props == nil {
		return
	}
	for _, v := range props.XValidations {
		*rules = append(*rules, v.Rule)
	}
	for _, p := range props.Properties {
		collectRules(&p, rules)
	}
	if props.Items != nil {
		collectRules(props.Items.Schema, rules)
	}
	if props.AdditionalProperties != nil {
		collectRules(props.AdditionalProperties.Schema, rules)
	}
}

// TestRulesCompileWithTheOldestSupportedCELEnvironment keeps the rules to the
// functions a 1.25 API server has, so the CRD does not need a newer cluster.
func TestRulesCompileWithTheOldestSupportedCELEnvironment(t *testing.T) {
	env := environment.MustBaseEnvSet(oldestCELKubernetes, true).NewExpressionsEnv()
	env, err := env.Extend(celgo.Variable("self", celgo.DynType), celgo.Variable("oldSelf", celgo.DynType))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"onp.zzzinho.github.io_machines.yaml", "onp.zzzinho.github.io_nodepools.yaml"} {
		var rules []string
		collectRules(loadCRD(t, file).v1.Spec.Versions[0].Schema.OpenAPIV3Schema, &rules)
		if len(rules) == 0 {
			t.Fatalf("%s: no rules found", file)
		}
		for _, rule := range rules {
			if _, iss := env.Compile(rule); iss.Err() != nil {
				t.Errorf("%s: rule %q does not compile on Kubernetes %s: %v", file, rule, oldestCELKubernetes, iss.Err())
			}
		}
	}
}

// TestSchemaAcceptsOnlyWhatTheGoParserAccepts ties each pattern to the Go
// function that reads the value later. The schema may be stricter than the
// parser, never looser: a value it admits must not fail when ONP uses it.
func TestSchemaAcceptsOnlyWhatTheGoParserAccepts(t *testing.T) {
	machine := loadCRD(t, "onp.zzzinho.github.io_machines.yaml")
	pool := loadCRD(t, "onp.zzzinho.github.io_nodepools.yaml")

	durationOK := func(s string) bool {
		d, err := time.ParseDuration(s)
		return err == nil && d >= 0
	}
	for _, v := range []string{
		"0", "+0", "0s", "30s", "1h30m", "1.5h", ".5s", "1.s", "300ms", "5us", "5µs", "5μs", "10ns", "+5m", "1m1s",
		"", "5", "1d", "5 minutes", "-5m", "1m 1s", "s", ".s", "1h-30m", "1H", "m", "5m ", " 5m", "1h\n",
	} {
		t.Run("duration "+v, func(t *testing.T) {
			spec := poolBase + "cooldown: {scaleUp: " + quote(v) + "}"
			if accepted := len(pool.validate(t, manifest("NodePool", spec))) == 0; accepted && !durationOK(v) {
				t.Errorf("schema accepts %q but time.ParseDuration rejects it or it is negative", v)
			}
		})
	}

	macOK := func(s string) bool {
		mac, err := net.ParseMAC(s)
		return err == nil && len(mac) == 6
	}
	for _, v := range []string{
		"aa:bb:cc:dd:ee:ff", "AA-BB-CC-DD-EE-FF", "aa:bb-cc:dd-ee:ff", "aa-bb:cc-dd:ee-ff",
		"aabb.ccdd.eeff", "aa:bb:cc:dd:ee", "aa:bb:cc:dd:ee:ff:00:11", "aa:bb:cc:dd:ee:gg", "aa:bb:cc:dd:ee:ff\n",
	} {
		t.Run("mac "+v, func(t *testing.T) {
			spec := "nodeName: worker-1\npower: {provider: wol, wol: {macAddress: " + quote(v) + "}}"
			if accepted := len(machine.validate(t, manifest("Machine", spec))) == 0; accepted && !macOK(v) {
				t.Errorf("schema accepts %q but net.ParseMAC rejects it or it is not 6 bytes", v)
			}
		})
	}

	// resolveBroadcast in internal/power/wol splits host and port with
	// net.SplitHostPort and resolves the result with ResolveUDPAddr("udp4", ...).
	broadcastOK := func(s string) bool {
		if s == "" {
			return true
		}
		if _, _, err := net.SplitHostPort(s); err != nil {
			s = net.JoinHostPort(s, "9")
		}
		ap, err := netip.ParseAddrPort(s)
		// Sending to port 0 fails (EINVAL on Linux).
		return err == nil && ap.Addr().Is4() && ap.Port() != 0
	}
	for _, v := range []string{
		"", "255.255.255.255", "192.168.1.255", "192.168.1.255:7", "192.168.1.255:65535", "192.168.1.255:0",
		"192.168.1.256", "192.168.001.255", "192.168.1", "192.168.1.255:", "192.168.1.255:65536", "ff02::1", "[ff02::1]:9", "::ffff:192.168.1.255", "broadcast", "192.168.1.255\n",
	} {
		t.Run("broadcast "+v, func(t *testing.T) {
			spec := "nodeName: worker-1\npower: {provider: wol, wol: {macAddress: \"aa:bb:cc:dd:ee:ff\", broadcastAddress: " + quote(v) + "}}"
			if accepted := len(machine.validate(t, manifest("Machine", spec))) == 0; accepted && !broadcastOK(v) {
				t.Errorf("schema accepts %q but the agent cannot resolve it as an IPv4 UDP address", v)
			}
		})
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
