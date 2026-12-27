package crdvalidation

import (
	"slices"
	"testing"
)

type specCase struct {
	name string
	spec string
	// want lists the field paths the API server rejects; empty means accepted.
	want []string
}

func runSpecCases(t *testing.T, file, kind string, cases []specCase) {
	t.Helper()
	c := loadCRD(t, file)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := c.validate(t, manifest(kind, tc.spec))
			if !slices.Equal(got, tc.want) {
				t.Errorf("rejected paths = %v, want %v", got, tc.want)
			}
			if got, want := scriptRejects(t, kind, manifest(kind, tc.spec)), len(tc.want) > 0; got != want {
				t.Errorf("check-existing-objects.sh reports a violation = %v, the CRD = %v", got, want)
			}
		})
	}
}

const wolBase = `
nodeName: worker-1
power:
  provider: wol
  wol:
    macAddress: "aa:bb:cc:dd:ee:ff"
`

func TestMachineSpec(t *testing.T) {
	runSpecCases(t, "onp.zzzinho.github.io_machines.yaml", "Machine", []specCase{
		{name: "필수 필드만 적은 Machine 을 받는다", spec: wolBase},
		{name: "하이픈으로만 구분한 MAC 을 받는다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "AA-BB-CC-DD-EE-FF"}}`},
		{name: "nodeName 이 비어 있으면 거부한다", spec: `
nodeName: ""
power: {provider: wol, wol: {macAddress: "aa:bb:cc:dd:ee:ff"}}`,
			want: []string{"spec.nodeName"}},

		{name: "provider 가 wol 이고 wol 블록이 있으면 받는다", spec: wolBase},
		{name: "provider 가 wol 인데 wol 블록이 없으면 거부한다", spec: `
nodeName: worker-1
power: {provider: wol}`,
			want: []string{"spec.power"}},

		{name: "MAC 의 구분자를 섞으면 거부한다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "aa:bb-cc:dd-ee:ff"}}`,
			want: []string{"spec.power.wol.macAddress"}},

		{name: "broadcastAddress 를 빈 문자열로 두면 기본값을 뜻하므로 받는다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "aa:bb:cc:dd:ee:ff", broadcastAddress: ""}}`},
		{name: "broadcastAddress 에 IPv4 주소를 받는다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "aa:bb:cc:dd:ee:ff", broadcastAddress: "192.168.1.255"}}`},
		{name: "broadcastAddress 에 UDP 포트를 붙인 IPv4 주소를 받는다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "aa:bb:cc:dd:ee:ff", broadcastAddress: "192.168.1.255:7"}}`},
		{name: "broadcastAddress 가 IPv6 이면 거부한다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "aa:bb:cc:dd:ee:ff", broadcastAddress: "ff02::1"}}`,
			want: []string{"spec.power.wol.broadcastAddress"}},
		{name: "broadcastAddress 의 옥텟이 255 를 넘으면 거부한다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "aa:bb:cc:dd:ee:ff", broadcastAddress: "192.168.1.256"}}`,
			want: []string{"spec.power.wol.broadcastAddress"}},
		{name: "broadcastAddress 의 포트가 65535 를 넘으면 거부한다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "aa:bb:cc:dd:ee:ff", broadcastAddress: "192.168.1.255:65536"}}`,
			want: []string{"spec.power.wol.broadcastAddress"}},
		{name: "broadcastAddress 가 IP 주소가 아닌 문자열이면 거부한다", spec: `
nodeName: worker-1
power: {provider: wol, wol: {macAddress: "aa:bb:cc:dd:ee:ff", broadcastAddress: "broadcast"}}`,
			want: []string{"spec.power.wol.broadcastAddress"}},

		{name: "정수·문자열·소수·밀리 단위 capacity 를 받는다", spec: wolBase + `
capacity: {cpu: 8, memory: 32Gi, ephemeral-storage: "0", nvidia.com/gpu: "1", pods: "110", hugepages-2Mi: 1.5Gi, custom.example/unit: 500m}`},
		{name: "정수로 적은 음수 capacity 를 거부한다", spec: wolBase + `
capacity: {cpu: -1}`,
			want: []string{"spec.capacity"}},
		{name: "문자열로 적은 음수 capacity 를 거부한다", spec: wolBase + `
capacity: {cpu: "8", memory: "-32Gi"}`,
			want: []string{"spec.capacity"}},
		{name: "capacity 가 64 개를 넘으면 거부한다", spec: wolBase + "\ncapacity:\n" + manyResources(65),
			want: []string{"spec.capacity"}},
	})
}

func manyResources(n int) string {
	var out string
	for i := 0; i < n; i++ {
		out += "  r" + string(rune('a'+i/26)) + string(rune('a'+i%26)) + ".example/x: \"1\"\n"
	}
	return out
}

const poolBase = `
machineSelector:
  matchLabels: {onp.zzzinho.github.io/pool: edge}
`

func TestNodePoolSpec(t *testing.T) {
	runSpecCases(t, "onp.zzzinho.github.io_nodepools.yaml", "NodePool", []specCase{
		{name: "selector 만 있는 NodePool 을 받는다", spec: poolBase},

		{name: "Go 가 읽는 모든 모양의 duration 을 받는다", spec: poolBase + `
disruption: {consolidationPolicy: WhenEmpty, consolidateAfter: 1h30m}
cooldown: {scaleUp: 1.5h, scaleDown: 90s}`},
		{name: "0 과 0s 는 즉시를 뜻하므로 받는다", spec: poolBase + `
disruption: {consolidationPolicy: WhenEmpty, consolidateAfter: "0"}
cooldown: {scaleUp: 0s, scaleDown: "0"}`},
		{name: "consolidateAfter 에 공백이 든 duration 을 거부한다", spec: poolBase + `
disruption: {consolidationPolicy: WhenEmpty, consolidateAfter: "5 minutes"}`,
			want: []string{"spec.disruption.consolidateAfter"}},
		{name: "consolidateAfter 에 일 단위를 거부한다", spec: poolBase + `
disruption: {consolidationPolicy: WhenEmpty, consolidateAfter: 1d}`,
			want: []string{"spec.disruption.consolidateAfter"}},
		{name: "consolidateAfter 에 단위 없는 숫자를 거부한다", spec: poolBase + `
disruption: {consolidationPolicy: WhenEmpty, consolidateAfter: "300"}`,
			want: []string{"spec.disruption.consolidateAfter"}},
		{name: "consolidateAfter 가 빈 문자열이면 거부한다", spec: poolBase + `
disruption: {consolidationPolicy: WhenEmpty, consolidateAfter: ""}`,
			want: []string{"spec.disruption.consolidateAfter"}},
		{name: "consolidateAfter 가 음수이면 거부한다", spec: poolBase + `
disruption: {consolidationPolicy: WhenEmpty, consolidateAfter: -5m}`,
			want: []string{"spec.disruption.consolidateAfter"}},
		{name: "cooldown.scaleUp 에 공백이 든 duration 을 거부한다", spec: poolBase + `
cooldown: {scaleUp: "1 hour"}`,
			want: []string{"spec.cooldown.scaleUp"}},
		{name: "cooldown.scaleDown 이 음수이면 거부한다", spec: poolBase + `
cooldown: {scaleDown: -30s}`,
			want: []string{"spec.cooldown.scaleDown"}},

		{name: "minNodes 와 maxNodes 가 같으면 받는다", spec: poolBase + `
minNodes: 2
maxNodes: 2`},
		{name: "maxNodes 없이 minNodes 만 있으면 받는다", spec: poolBase + `
minNodes: 3`},
		{name: "minNodes 가 maxNodes 보다 크면 거부한다", spec: poolBase + `
minNodes: 3
maxNodes: 2`,
			want: []string{"spec"}},

		{name: "drain timeout 이 cordon 대기와 폴링 한 번을 합친 20초이면 받는다", spec: poolBase + `
drain: {timeoutSeconds: 20}`},
		{name: "drain timeout 이 20초보다 짧으면 거부한다", spec: poolBase + `
drain: {timeoutSeconds: 19}`,
			want: []string{"spec.drain.timeoutSeconds"}},

		{name: "Kubernetes 가 받는 세 effect 의 taint 를 받는다", spec: poolBase + `
template:
  taints:
  - {key: gpu, value: "true", effect: NoSchedule}
  - {key: example.com/soft, effect: PreferNoSchedule}
  - {key: example.com/evict, effect: NoExecute}`},
		{name: "taint 의 key 가 비어 있으면 거부한다", spec: poolBase + `
template:
  taints:
  - {key: "", effect: NoSchedule}`,
			want: []string{"spec.template.taints[0]"}},
		{name: "taint 의 effect 가 세 값이 아니면 거부한다", spec: poolBase + `
template:
  taints:
  - {key: gpu, effect: Never}`,
			want: []string{"spec.template.taints[0]"}},
	})
}
