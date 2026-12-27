package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
	"github.com/zzzinho/on-prem-node-provisioner/internal/metrics"
)

// scaleUpLatencySamples reads how many observations the scale-up latency
// histogram holds.
func scaleUpLatencySamples(t *testing.T) uint64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.ScaleUpLatencySeconds.Write(&m); err != nil {
		t.Fatalf("read histogram: %v", err)
	}
	return m.GetHistogram().GetSampleCount()
}

// TestPromoteToReadySurvivesStatusConflict: the move to Ready loses one status
// write to a Conflict (a stale cached Machine). The wake latency is still
// observed exactly once, and the Uncordoned Event — whose cordon was lifted
// before the write — is not lost.
//
// Not parallel: it counts observations on the process-wide histogram, which
// parallel tests also feed; sequential tests run before any parallel one resumes.
func TestPromoteToReadySurvivesStatusConflict(t *testing.T) {
	m := machine(v1alpha1.MachineStateBooting, nil)
	start := metav1.NewTime(time.Now().Add(-30 * time.Second))
	m.Status.BootStartTime = &start
	f := newFixture(t, m, onpCordonedReadyNode("node-a"))
	rec := record.NewFakeRecorder(32)
	f.r.Recorder = rec
	conflicts := 1
	f.r.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(schema.GroupResource{Group: "onp.zzzinho.github.io", Resource: "machines"}, obj.GetName(), nil)
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	before := scaleUpLatencySamples(t)

	for range 3 {
		_, _ = f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(m)})
		if f.getMachine(t).Status.State == v1alpha1.MachineStateReady {
			break
		}
	}

	if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateReady {
		t.Fatalf("state = %q, want Ready", got)
	}
	if got := scaleUpLatencySamples(t) - before; got != 1 {
		t.Errorf("scale-up latency observed %d times, want 1", got)
	}
	var uncordoned bool
	for len(rec.Events) > 0 {
		if strings.Contains(<-rec.Events, reasonUncordoned) {
			uncordoned = true
		}
	}
	if !uncordoned {
		t.Error("no Uncordoned Event although ONP lifted its cordon")
	}
	if f.getNode(t, "node-a").Spec.Unschedulable {
		t.Error("node still cordoned")
	}
}
