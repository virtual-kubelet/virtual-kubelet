package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	testingclock "k8s.io/utils/clock/testing"
)

func TestNotReadyError(t *testing.T) {
	n := newNodeNotReadyError(nil)
	assert.Assert(t, errors.Is(n, &nodeNotReadyError{}))
}

func TestBackoffEnsureLeaseWaitsOnce(t *testing.T) {
	client := fake.NewSimpleClientset()
	failed := false
	client.PrependReactor("get", "leases", func(ktesting.Action) (bool, runtime.Object, error) {
		if failed {
			return false, nil, nil
		}
		failed = true
		return true, nil, errors.New("api server is down")
	})

	start := time.Now()
	fakeClock := testingclock.NewFakeClock(start)
	c := &leaseController{
		leaseClient:          client.CoordinationV1().Leases(corev1.NamespaceNodeLease),
		leaseDurationSeconds: DefaultLeaseDuration,
		clock:                fakeClock,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	created := make(chan bool, 1)
	go func() {
		_, ok := c.backoffEnsureLease(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "uid"}})
		created <- ok
	}()

	for !fakeClock.HasWaiters() && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	fakeClock.Step(200 * time.Millisecond)

	assert.Assert(t, <-created)
	assert.Equal(t, fakeClock.Since(start), 200*time.Millisecond)
}
