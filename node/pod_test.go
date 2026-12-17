// Copyright © 2017 The virtual-kubelet authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package node

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	"golang.org/x/time/rate"
	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	core "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	testutil "github.com/virtual-kubelet/virtual-kubelet/internal/test/util"
)

type TestController struct {
	*PodController
	mock   *mockProviderAsync
	client *fake.Clientset
}

type uidMockProvider struct {
	*mockProviderAsync
	getPodUID       types.UID
	getPodStatusUID types.UID
}

type blockingLegacyProvider struct {
	*mockProviderAsync
	getStarted chan struct{}
	releaseGet chan struct{}
	secondGet  chan struct{}
	mu         sync.Mutex
	getCount   int
}

type getPodResultProvider struct {
	PodLifecycleHandler
	pod *corev1.Pod
	err error
}

type deletionUIDProvider struct {
	PodUIDLifecycleHandler
	pod       *corev1.Pod
	getErr    error
	deleteErr error
	lookups   []podUIDKey
	deleted   []*corev1.Pod
}

func (p *deletionUIDProvider) GetPodByUID(_ context.Context, namespace, name string, uid types.UID) (*corev1.Pod, error) {
	p.lookups = append(p.lookups, podUIDKey{Namespace: namespace, Name: name, UID: uid})
	return p.pod, p.getErr
}

func (p *deletionUIDProvider) DeletePod(_ context.Context, pod *corev1.Pod) error {
	p.deleted = append(p.deleted, pod)
	return p.deleteErr
}

var _ PodUIDLifecycleHandler = (*uidMockProvider)(nil)

func (p *blockingLegacyProvider) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	p.mu.Lock()
	p.getCount++
	call := p.getCount
	p.mu.Unlock()

	if call == 1 {
		close(p.getStarted)
		<-p.releaseGet
	} else {
		p.secondGet <- struct{}{}
	}
	return p.mockProvider.GetPod(ctx, namespace, name)
}

func (p *getPodResultProvider) GetPod(context.Context, string, string) (*corev1.Pod, error) {
	return p.pod, p.err
}

func (p *uidMockProvider) GetPodByUID(ctx context.Context, namespace, name string, uid types.UID) (*corev1.Pod, error) {
	p.getPodUID = uid
	pod, err := p.GetPod(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	if pod.UID != uid {
		return nil, errdefs.NotFoundf("pod %q with UID %q not found", name, uid)
	}
	return pod, nil
}

func (p *uidMockProvider) GetPodStatusByUID(ctx context.Context, namespace, name string, uid types.UID) (*corev1.PodStatus, error) {
	p.getPodStatusUID = uid
	pod, err := p.GetPodByUID(ctx, namespace, name, uid)
	if err != nil {
		return nil, err
	}
	return pod.Status.DeepCopy(), nil
}

func newTestController(opts ...func(*PodControllerConfig)) *TestController {
	fk8s := fake.NewClientset()

	rm := testutil.FakeResourceManager()
	p := newMockProvider()
	iFactory := kubeinformers.NewSharedInformerFactoryWithOptions(fk8s, 10*time.Minute)
	cfg := PodControllerConfig{
		PodClient:         fk8s.CoreV1(),
		PodInformer:       iFactory.Core().V1().Pods(),
		EventRecorder:     testutil.FakeEventRecorder(5),
		Provider:          p,
		ConfigMapInformer: iFactory.Core().V1().ConfigMaps(),
		SecretInformer:    iFactory.Core().V1().Secrets(),
		ServiceInformer:   iFactory.Core().V1().Services(),
		SyncPodsFromKubernetesRateLimiter: workqueue.NewTypedMaxOfRateLimiter[any](
			// The default upper bound is 1000 seconds. Let's not use that.
			workqueue.NewTypedItemExponentialFailureRateLimiter[any](5*time.Millisecond, 10*time.Millisecond),
			&workqueue.TypedBucketRateLimiter[any]{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
		),
		SyncPodStatusFromProviderRateLimiter: workqueue.NewTypedMaxOfRateLimiter[any](
			// The default upper bound is 1000 seconds. Let's not use that.
			workqueue.NewTypedItemExponentialFailureRateLimiter[any](5*time.Millisecond, 10*time.Millisecond),
			&workqueue.TypedBucketRateLimiter[any]{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
		),
		DeletePodsFromKubernetesRateLimiter: workqueue.NewTypedMaxOfRateLimiter[any](
			// The default upper bound is 1000 seconds. Let's not use that.
			workqueue.NewTypedItemExponentialFailureRateLimiter[any](5*time.Millisecond, 10*time.Millisecond),
			&workqueue.TypedBucketRateLimiter[any]{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
		),
	}
	for _, o := range opts {
		o(&cfg)
	}
	podController, err := NewPodController(cfg)

	if err != nil {
		panic(err)
	}
	// Override the resource manager in the contructor with our own.
	podController.resourceManager = rm

	return &TestController{
		PodController: podController,
		mock:          p,
		client:        fk8s,
	}
}

func withUIDMockProvider(provider **uidMockProvider) func(*PodControllerConfig) {
	return func(cfg *PodControllerConfig) {
		*provider = &uidMockProvider{mockProviderAsync: cfg.Provider.(*mockProviderAsync)}
		cfg.Provider = UIDBasedProvider(*provider)
	}
}

// Run starts the informer and runs the pod controller
func (tc *TestController) Run(ctx context.Context, n int) error {
	go tc.podsInformer.Informer().Run(ctx.Done())
	return tc.PodController.Run(ctx, n)
}

func TestPodsEqual(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "nginx",
					Image: "nginx:1.15.12-perl",
					Ports: []corev1.ContainerPort{
						{
							ContainerPort: 443,
							Protocol:      "tcp",
						},
					},
				},
			},
		},
	}

	p2 := p1.DeepCopy()

	assert.Assert(t, podsEqual(p1, p2))
}

func TestPodsDifferent(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	p2 := p1.DeepCopy()
	p2.Spec.Containers[0].Image = "nginx:1.15.12-perl"

	assert.Assert(t, !podsEqual(p1, p2))
}

func TestPodsDifferentIgnoreValue(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	p2 := p1.DeepCopy()
	p2.Status.Phase = corev1.PodFailed

	assert.Assert(t, podsEqual(p1, p2))
}

func TestPodsEqualNilVersusEmptyFields(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	// Providers may return empty but non-nil maps and slices where the pod
	// received from Kubernetes has nil ones. Both mean the same thing and
	// must not be reported as a spec change.
	p2 := p1.DeepCopy()
	p2.Labels = map[string]string{}
	p2.Annotations = map[string]string{}
	p2.Spec.Tolerations = []corev1.Toleration{}
	p2.Spec.InitContainers = []corev1.Container{}
	p2.Spec.EphemeralContainers = []corev1.EphemeralContainer{}
	p2.Spec.Containers[0].Env = []corev1.EnvVar{}

	assert.Assert(t, podsEqual(p1, p2))
}

func TestPodsDifferentNonEmptyVersusEmptyFields(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	// The nil versus empty relaxation must not hide actual changes.
	testCases := []struct {
		name   string
		mutate func(pod *corev1.Pod)
	}{
		{
			name:   "label added",
			mutate: func(pod *corev1.Pod) { pod.Labels = map[string]string{"test": "test"} },
		},
		{
			name:   "annotation added",
			mutate: func(pod *corev1.Pod) { pod.Annotations = map[string]string{"test": "test"} },
		},
		{
			name:   "toleration added",
			mutate: func(pod *corev1.Pod) { pod.Spec.Tolerations = []corev1.Toleration{{Key: "test"}} },
		},
		{
			name:   "env var added",
			mutate: func(pod *corev1.Pod) { pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "TEST", Value: "test"}} },
		},
		{
			name:   "container removed",
			mutate: func(pod *corev1.Pod) { pod.Spec.Containers = []corev1.Container{} },
		},
	}

	for _, tc := range testCases {
		p2 := p1.DeepCopy()
		tc.mutate(p2)
		assert.Assert(t, !podsEqual(p1, p2), tc.name)
	}
}

func TestPodShouldEnqueueDifferentDeleteTimeStamp(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	p2 := p1.DeepCopy()
	now := v1.NewTime(time.Now())
	p2.DeletionTimestamp = &now
	assert.Assert(t, podShouldEnqueue(p1, p2))
}

func TestPodShouldEnqueueDifferentLabel(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	p2 := p1.DeepCopy()
	p2.Labels = map[string]string{"test": "test"}
	assert.Assert(t, podShouldEnqueue(p1, p2))
}

func TestPodShouldEnqueueDifferentAnnotation(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	p2 := p1.DeepCopy()
	p2.Annotations = map[string]string{"test": "test"}
	assert.Assert(t, podShouldEnqueue(p1, p2))
}

func TestPodShouldNotEnqueueDifferentStatus(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	p2 := p1.DeepCopy()
	p2.Status.Phase = corev1.PodSucceeded
	assert.Assert(t, !podShouldEnqueue(p1, p2))
}

func TestPodShouldEnqueueDifferentDeleteGraceTime(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	p2 := p1.DeepCopy()
	oldTime := v1.NewTime(time.Now().Add(5))
	newTime := v1.NewTime(time.Now().Add(10))
	oldGraceTime := int64(5)
	newGraceTime := int64(10)
	p1.DeletionGracePeriodSeconds = &oldGraceTime
	p2.DeletionTimestamp = &oldTime

	p2.DeletionGracePeriodSeconds = &newGraceTime
	p2.DeletionTimestamp = &newTime
	assert.Assert(t, podShouldEnqueue(p1, p2))
}

func TestPodShouldEnqueueGraceTimeChanged(t *testing.T) {
	p1 := &corev1.Pod{
		Spec: newPodSpec(),
	}

	p2 := p1.DeepCopy()
	graceTime := int64(30)
	p2.DeletionGracePeriodSeconds = &graceTime
	assert.Assert(t, podShouldEnqueue(p1, p2))
}

func TestPodCreateNewPod(t *testing.T) {
	svr := newTestController()

	pod := &corev1.Pod{}
	pod.Namespace = "default" //nolint:goconst
	pod.Name = "nginx"        //nolint:goconst
	pod.Spec = newPodSpec()

	err := svr.createOrUpdatePod(context.Background(), pod.DeepCopy())

	assert.Check(t, is.Nil(err))
	// createOrUpdate called CreatePod but did not call UpdatePod because the pod did not exist
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))
}

func TestPodCreateNewPodWithDifferentUID(t *testing.T) {
	var provider *uidMockProvider
	svr := newTestController(withUIDMockProvider(&provider))

	oldPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "old-uid"},
		Spec:       newPodSpec(),
	}
	key, err := buildKey(oldPod)
	assert.NilError(t, err)
	svr.mock.pods.Store(key, oldPod)

	newPod := oldPod.DeepCopy()
	newPod.UID = "new-uid"
	assert.NilError(t, svr.createOrUpdatePod(context.Background(), newPod))

	assert.Check(t, is.Equal(provider.getPodUID, newPod.UID))
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))
	stored, ok := svr.mock.pods.Load(key)
	assert.Assert(t, ok)
	assert.Check(t, is.Equal(stored.(*corev1.Pod).UID, newPod.UID))
}

func TestUIDProviderAsyncStatusNotification(t *testing.T) {
	var provider *uidMockProvider
	c := newTestController(withUIDMockProvider(&provider))
	ctx := context.Background()

	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "pod-uid"},
		Spec:       newPodSpec(),
	}
	key := newPodUIDKey(pod).String()
	c.knownPods.Store(key, &knownPod{})

	assert.NilError(t, c.podsInformer.Informer().GetStore().Add(pod))
	if _, ok := c.provider.(asyncProvider); !ok {
		t.Fatal("UID-aware notifier provider was wrapped as a synchronous provider")
	}

	provider.NotifyPods(ctx, func(pod *corev1.Pod) {
		c.enqueuePodStatusUpdate(ctx, pod.DeepCopy())
	})
	updated := pod.DeepCopy()
	updated.Status.Phase = corev1.PodRunning
	provider.notifier(updated)

	obj, ok := c.knownPods.Load(key)
	assert.Assert(t, ok)
	known := obj.(*knownPod)
	known.Lock()
	assert.Check(t, is.Equal(known.lastPodStatusReceivedFromProvider.Status.Phase, corev1.PodRunning))
	known.Unlock()
	assert.Check(t, is.Equal(c.SyncPodStatusFromProviderQueueLen(), 1))
}

func TestStaleUIDPodEventsDoNotDeleteOrUpdateRecreatedPod(t *testing.T) {
	var provider *uidMockProvider
	c := newTestController(withUIDMockProvider(&provider))
	ctx := context.Background()

	currentPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "current-uid"},
		Spec:       newPodSpec(),
	}
	key, err := buildKey(currentPod)
	assert.NilError(t, err)
	c.mock.pods.Store(key, currentPod)
	assert.NilError(t, c.podsInformer.Informer().GetStore().Add(currentPod))

	staleKey := newPodUIDKey(currentPod)
	staleKey.UID = "stale-uid"
	c.knownPods.Store(staleKey.String(), &knownPod{})
	provider.NotifyPods(ctx, func(pod *corev1.Pod) {
		c.enqueuePodStatusUpdate(ctx, pod.DeepCopy())
	})
	stalePod := currentPod.DeepCopy()
	stalePod.UID = staleKey.UID
	provider.notifier(stalePod)
	assert.Check(t, is.Equal(c.SyncPodStatusFromProviderQueueLen(), 1))

	if err := c.syncPodFromKubernetesHandler(ctx, staleKey.String()); err != nil {
		t.Fatal(err)
	}
	if err := c.syncPodStatusFromProviderHandler(ctx, staleKey.String()); err != nil {
		t.Fatal(err)
	}

	assert.Check(t, is.Equal(c.mock.deletes.read(), 0))
	assert.Check(t, is.Equal(provider.getPodUID, types.UID("")))
	assert.Check(t, is.Len(c.client.Actions(), 0))
	stored, ok := c.mock.pods.Load(key)
	assert.Assert(t, ok)
	assert.Check(t, is.Equal(stored.(*corev1.Pod).UID, currentPod.UID))
}

func TestLegacyProviderDoesNotDeleteRecreatedPodFromStaleUIDEvent(t *testing.T) {
	c := newTestController()
	ctx := context.Background()

	currentPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "current-uid"},
		Spec:       newPodSpec(),
	}
	key, err := buildKey(currentPod)
	assert.NilError(t, err)
	providerPod := currentPod.DeepCopy()
	providerPod.UID = ""
	c.mock.pods.Store(key, providerPod)
	assert.NilError(t, c.podsInformer.Informer().GetStore().Add(currentPod))

	staleKey := newPodUIDKey(currentPod)
	staleKey.UID = "stale-uid"
	if err := c.syncPodFromKubernetesHandler(ctx, staleKey.String()); err != nil {
		t.Fatal(err)
	}

	assert.Check(t, is.Equal(c.mock.deletes.read(), 0))
	stored, ok := c.mock.pods.Load(key)
	assert.Assert(t, ok)
	assert.Check(t, is.Equal(stored.(*corev1.Pod).UID, types.UID("")))
}

func TestLegacyProviderSerializesSameNameReconciliations(t *testing.T) {
	var provider *blockingLegacyProvider
	c := newTestController(func(cfg *PodControllerConfig) {
		provider = &blockingLegacyProvider{
			mockProviderAsync: cfg.Provider.(*mockProviderAsync),
			getStarted:        make(chan struct{}),
			releaseGet:        make(chan struct{}),
			secondGet:         make(chan struct{}, 1),
		}
		cfg.Provider = provider
	})
	ctx := context.Background()
	defer func() {
		select {
		case <-provider.releaseGet:
		default:
			close(provider.releaseGet)
		}
	}()

	oldPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "old-uid"},
		Spec:       newPodSpec(),
	}
	providerPod := oldPod.DeepCopy()
	providerPod.Spec.Containers[0].Image = "provider-image"
	key, err := buildKey(oldPod)
	assert.NilError(t, err)
	c.mock.pods.Store(key, providerPod)
	assert.NilError(t, c.podsInformer.Informer().GetStore().Add(oldPod))
	c.knownPods.Store(newPodUIDKey(oldPod).String(), &knownPod{})

	oldDone := make(chan error, 1)
	go func() {
		oldDone <- c.syncPodFromKubernetesHandler(ctx, newPodUIDKey(oldPod).String())
	}()
	<-provider.getStarted

	newPod := oldPod.DeepCopy()
	newPod.UID = "new-uid"
	newPod.Spec.Containers[0].Image = "new-image"
	assert.NilError(t, c.podsInformer.Informer().GetStore().Update(newPod))
	c.knownPods.Store(newPodUIDKey(newPod).String(), &knownPod{})

	newDone := make(chan error, 1)
	go func() {
		newDone <- c.syncPodFromKubernetesHandler(ctx, newPodUIDKey(newPod).String())
	}()
	select {
	case <-provider.secondGet:
		t.Fatal("same-name provider lookup was not serialized")
	case <-time.After(25 * time.Millisecond):
	}

	close(provider.releaseGet)
	assert.NilError(t, <-oldDone)
	assert.NilError(t, <-newDone)

	stored, ok := c.mock.pods.Load(key)
	assert.Assert(t, ok)
	assert.Check(t, is.Equal(stored.(*corev1.Pod).UID, newPod.UID))
}

func TestLegacyProviderUIDLookupValidatesPodReturnedWithError(t *testing.T) {
	lookupErr := fmt.Errorf("lookup failed")
	mismatch := &corev1.Pod{ObjectMeta: v1.ObjectMeta{UID: "different-uid"}}
	matching := &corev1.Pod{ObjectMeta: v1.ObjectMeta{UID: "expected-uid"}}

	for _, tt := range []struct {
		name         string
		pod          *corev1.Pod
		wantPod      *corev1.Pod
		wantErr      error
		wantNotFound bool
	}{
		{name: "mismatched UID", pod: mismatch, wantNotFound: true},
		{name: "matching UID", pod: matching, wantPod: matching, wantErr: lookupErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider := &uidProviderWrapper{PodLifecycleHandler: &getPodResultProvider{pod: tt.pod, err: lookupErr}}
			gotPod, gotErr := provider.GetPodByUID(context.Background(), "default", "nginx", "expected-uid")
			assert.Check(t, is.Equal(gotPod, tt.wantPod))
			if tt.wantNotFound {
				assert.Assert(t, errdefs.IsNotFound(gotErr))
			} else {
				assert.Check(t, is.Equal(gotErr, tt.wantErr))
			}
		})
	}
}

func TestPodUpdateTreatsUIDChangeAsDeleteAndAdd(t *testing.T) {
	c := newTestController()
	oldPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "old-uid"},
	}
	newPod := oldPod.DeepCopy()
	newPod.UID = "new-uid"
	oldKey := newPodUIDKey(oldPod).String()
	newKey := newPodUIDKey(newPod).String()
	c.knownPods.Store(oldKey, &knownPod{})

	assert.Assert(t, c.handlePodUIDChange(context.Background(), oldPod, newPod))

	_, oldKnown := c.knownPods.Load(oldKey)
	_, newKnown := c.knownPods.Load(newKey)
	assert.Check(t, !oldKnown)
	assert.Check(t, newKnown)
	assert.Check(t, is.Equal(c.SyncPodsFromKubernetesQueueUnprocessedLen(), 2))
}

func TestDeleteDanglingPodsRemovesRecreatedPodWithOldUID(t *testing.T) {
	c := newTestController()
	ctx := context.Background()

	oldPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "old-uid"},
		Spec:       newPodSpec(),
	}
	key, err := buildKey(oldPod)
	assert.NilError(t, err)
	c.mock.pods.Store(key, oldPod)

	currentPod := oldPod.DeepCopy()
	currentPod.UID = "current-uid"
	assert.NilError(t, c.podsInformer.Informer().GetStore().Add(currentPod))

	c.deleteDanglingPods(ctx, 1)

	assert.Check(t, is.Equal(c.mock.deletes.read(), 1))
	_, exists := c.mock.pods.Load(key)
	assert.Check(t, !exists)
}

func TestSyncProviderWrapperUsesUIDStatusLookup(t *testing.T) {
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "pod-uid"},
		Spec:       newPodSpec(),
	}
	podInformer := kubeinformers.NewSharedInformerFactory(fake.NewClientset(), 0).Core().V1().Pods()
	assert.NilError(t, podInformer.Informer().GetStore().Add(pod))
	provider := &uidMockProvider{mockProviderAsync: newMockProvider()}
	if err := provider.CreatePod(ctx, pod.DeepCopy()); err != nil {
		t.Fatal(err)
	}

	var notified *corev1.Pod
	wrapper := &syncProviderWrapper{
		PodUIDLifecycleHandler: provider,
		l:                      podInformer.Lister(),
		notify:                 func(pod *corev1.Pod) { notified = pod },
	}
	if err := wrapper.updatePodStatus(ctx, pod); err != nil {
		t.Fatal(err)
	}
	assert.Check(t, is.Equal(provider.getPodStatusUID, pod.UID))
	assert.Assert(t, notified != nil)
	assert.Check(t, is.Equal(notified.UID, pod.UID))
}

func TestLegacyProviderPreservesNotifier(t *testing.T) {
	ctx := context.Background()
	c := newTestController()
	provider, ok := c.provider.(asyncProvider)
	assert.Assert(t, ok, "legacy async provider must retain PodNotifier")

	var notified *corev1.Pod
	provider.NotifyPods(ctx, func(pod *corev1.Pod) { notified = pod })
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "pod-uid"},
		Spec:       newPodSpec(),
	}
	assert.NilError(t, provider.CreatePod(ctx, pod.DeepCopy()))
	assert.Assert(t, notified != nil)
	assert.Check(t, is.Equal(notified.UID, pod.UID))
	assert.Check(t, is.Equal(notified.Status.Phase, corev1.PodRunning))
}

func TestLegacySyncProviderRemainsSynchronous(t *testing.T) {
	c := newTestController(func(cfg *PodControllerConfig) {
		cfg.Provider = newSyncMockProvider()
	})
	_, ok := c.provider.(PodNotifier)
	assert.Check(t, !ok)
}

func TestLegacySyncProviderDoesNotReportOldUIDStatus(t *testing.T) {
	ctx := context.Background()
	currentPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Namespace:         "default",
			Name:              "nginx",
			UID:               "current-uid",
			CreationTimestamp: v1.NewTime(time.Now().Add(-2 * time.Minute)),
		},
		Spec:   newPodSpec(),
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	oldPod := currentPod.DeepCopy()
	oldPod.UID = "old-uid"
	oldPod.Status.Phase = corev1.PodSucceeded

	podInformer := kubeinformers.NewSharedInformerFactory(fake.NewClientset(), 0).Core().V1().Pods()
	assert.NilError(t, podInformer.Informer().GetStore().Add(currentPod))

	provider := newMockProvider()
	key, err := buildKey(oldPod)
	assert.NilError(t, err)
	provider.pods.Store(key, oldPod)

	var notified *corev1.Pod
	wrapper := &syncProviderWrapper{
		PodUIDLifecycleHandler: &uidProviderWrapper{PodLifecycleHandler: provider},
		l:                      podInformer.Lister(),
		notify:                 func(pod *corev1.Pod) { notified = pod },
	}
	assert.NilError(t, wrapper.updatePodStatus(ctx, currentPod))
	assert.Assert(t, notified != nil)
	assert.Check(t, is.Equal(notified.UID, currentPod.UID))
	assert.Check(t, is.Equal(notified.Status.Phase, corev1.PodFailed))
	assert.Check(t, is.Equal(notified.Status.Reason, podStatusReasonNotFound))
}

func TestPodCreateNewPodWithNoDownwardAPIResolution(t *testing.T) {
	svr := newTestController()
	svr.skipDownwardAPIResolution = true

	pod := &corev1.Pod{}
	pod.Namespace = "default" //nolint:goconst
	pod.Name = "nginx"        //nolint:goconst
	pod.Spec = newPodSpec()
	pod.Spec.Containers[0].Env = []corev1.EnvVar{
		{
			Name: "MY_NODE_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "spec.nodeName",
				},
			},
		},
	}

	err := svr.createOrUpdatePod(context.Background(), pod.DeepCopy())
	assert.Check(t, is.Nil(err))

	// createOrUpdate called CreatePod but did not call UpdatePod because the pod did not exist
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))

	// make sure the downward API field in env was left alone
	key, err := buildKey(pod)
	assert.Check(t, is.Nil(err))
	createdPod, ok := svr.mock.pods.Load(key)
	assert.Check(t, ok)

	// createdPod went through the pod controller logic, make sure the downward API wasn't resolved
	assert.Check(t, is.DeepEqual(createdPod.(*corev1.Pod).Spec.Containers[0].Env, pod.Spec.Containers[0].Env))
}

func TestPodUpdateExisting(t *testing.T) {
	svr := newTestController()

	pod := &corev1.Pod{}
	pod.Namespace = "default"
	pod.Name = "nginx"
	pod.Spec = newPodSpec()

	err := svr.createOrUpdatePod(context.Background(), pod.DeepCopy())
	assert.Check(t, is.Nil(err))
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))

	pod2 := pod.DeepCopy()
	pod2.Spec.Containers[0].Image = "nginx:1.15.12-perl"

	err = svr.createOrUpdatePod(context.Background(), pod2.DeepCopy())
	assert.Check(t, is.Nil(err))

	// createOrUpdate didn't call CreatePod but did call UpdatePod because the spec changed
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 1))
}

func TestPodNoSpecChange(t *testing.T) {
	svr := newTestController()

	pod := &corev1.Pod{}
	pod.Namespace = "default"
	pod.Name = "nginx"
	pod.Spec = newPodSpec()

	err := svr.createOrUpdatePod(context.Background(), pod.DeepCopy())
	assert.Check(t, is.Nil(err))
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))

	err = svr.createOrUpdatePod(context.Background(), pod.DeepCopy())
	assert.Check(t, is.Nil(err))

	// createOrUpdate didn't call CreatePod or UpdatePod, spec didn't change
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))
}

func TestPodNoSpecChangeWithNilVersusEmptyFields(t *testing.T) {
	svr := newTestController()

	pod := &corev1.Pod{}
	pod.Namespace = "default"
	pod.Name = "nginx"
	pod.Spec = newPodSpec()

	err := svr.createOrUpdatePod(context.Background(), pod.DeepCopy())
	assert.Check(t, is.Nil(err))
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))

	key, err := buildKey(pod)
	assert.Check(t, is.Nil(err))
	createdPod, ok := svr.mock.pods.Load(key)
	assert.Check(t, ok)

	// The pod resolved for the provider has empty but non-nil maps and
	// slices, and some providers report nil for those instead. Both describe
	// the same pod, so the provider should not be updated.
	storedPod := createdPod.(*corev1.Pod).DeepCopy()
	storedPod.Labels = map[string]string{}
	storedPod.Annotations = map[string]string{}
	storedPod.Spec.Tolerations = []corev1.Toleration{}
	storedPod.Spec.Containers[0].Env = nil
	storedPod.Spec.Containers[0].EnvFrom = nil
	svr.mock.pods.Store(key, storedPod)

	err = svr.createOrUpdatePod(context.Background(), pod.DeepCopy())
	assert.Check(t, is.Nil(err))

	// createOrUpdate didn't call CreatePod or UpdatePod, spec didn't change
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))
}

func TestPodNoSpecChangeWithResolvedEnvOrderDifference(t *testing.T) {
	svr := newTestController()
	svr.resourceManager = testutil.FakeResourceManager(testutil.FakeConfigMap("default", "pod-env", map[string]string{
		"ALPHA": "1",
		"BETA":  "2",
	}))

	pod := &corev1.Pod{}
	pod.Namespace = "default"
	pod.Name = "nginx"
	pod.Spec = newPodSpec()
	pod.Spec.EnableServiceLinks = new(false)
	pod.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{
		ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "pod-env"},
		},
	}}

	err := svr.createOrUpdatePod(context.Background(), pod.DeepCopy())
	assert.Check(t, is.Nil(err))
	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))

	key, err := buildKey(pod)
	assert.Check(t, is.Nil(err))
	createdPod, ok := svr.mock.pods.Load(key)
	assert.Check(t, ok)

	storedPod := createdPod.(*corev1.Pod).DeepCopy()
	storedPod.Spec.Containers[0].Env = []corev1.EnvVar{
		storedPod.Spec.Containers[0].Env[1],
		storedPod.Spec.Containers[0].Env[0],
	}
	svr.mock.pods.Store(key, storedPod)

	err = svr.createOrUpdatePod(context.Background(), pod.DeepCopy())
	assert.Check(t, is.Nil(err))

	assert.Check(t, is.Equal(svr.mock.creates.read(), 1))
	assert.Check(t, is.Equal(svr.mock.updates.read(), 0))
}

func TestPodStatusDelete(t *testing.T) {
	ctx := context.Background()
	c := newTestController()
	pod := &corev1.Pod{}
	pod.Namespace = "default"
	pod.Name = "nginx"
	pod.Spec = newPodSpec()
	fk8s := fake.NewClientset(pod)
	c.client = fk8s
	c.PodController.client = fk8s.CoreV1()
	podCopy := pod.DeepCopy()
	deleteTime := v1.Time{Time: time.Now().Add(30 * time.Second)}
	podCopy.DeletionTimestamp = &deleteTime
	key := newPodUIDKey(pod).String()
	c.knownPods.Store(key, &knownPod{lastPodStatusReceivedFromProvider: podCopy})

	// test pod in provider delete
	err := c.updatePodStatus(ctx, pod, key)
	if err != nil {
		t.Fatal("pod updated failed")
	}
	newPod, err := c.client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, v1.GetOptions{})
	if err != nil && !errors.IsNotFound(err) {
		t.Fatalf("Get pod %v failed", key)
	}

	if newPod != nil && !reflect.ValueOf(*newPod).IsZero() && newPod.DeletionTimestamp == nil {
		t.Fatalf("Pod %v delete failed", key)
	}
	t.Logf("pod delete success")

	// test pod in provider delete
	pod.DeletionTimestamp = &deleteTime
	if _, err = c.client.CoreV1().Pods(pod.Namespace).Create(ctx, pod, v1.CreateOptions{}); err != nil {
		t.Fatal("Parepare pod in k8s failed")
	}
	podCopy.Status.ContainerStatuses = []corev1.ContainerStatus{
		{
			State: corev1.ContainerState{
				Waiting: nil,
				Running: nil,
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 1,
					Message:  "Exit",
				},
			},
		},
	}
	c.knownPods.Store(key, &knownPod{lastPodStatusReceivedFromProvider: podCopy})
	err = c.updatePodStatus(ctx, pod, key)
	if err != nil {
		t.Fatalf("pod updated failed %v", err)
	}
	newPod, err = c.client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, v1.GetOptions{})
	if err != nil && !errors.IsNotFound(err) {
		t.Fatalf("Get pod %v failed", key)
	}
	if newPod.DeletionTimestamp == nil {
		t.Fatalf("Pod %v delete failed", key)
	}
	if newPod.Status.ContainerStatuses[0].State.Terminated == nil {
		t.Fatalf("Pod status %v update failed", key)
	}
	t.Logf("pod updated, container status: %+v, pod delete Time: %v", newPod.Status.ContainerStatuses[0].State.Terminated, newPod.DeletionTimestamp)
}

func TestUpdatePodStatusUsesKubernetesResourceVersion(t *testing.T) {
	ctx := context.Background()
	c := newTestController()

	k8sPod := &corev1.Pod{}
	k8sPod.Namespace = "default"
	k8sPod.Name = "nginx"
	k8sPod.ResourceVersion = "123"
	k8sPod.Spec = newPodSpec()

	fk8s := fake.NewClientset(k8sPod)
	c.client = fk8s
	c.PodController.client = fk8s.CoreV1()

	podFromKubernetes := k8sPod.DeepCopy()
	podFromKubernetes.ResourceVersion = "123"

	podFromProvider := k8sPod.DeepCopy()
	podFromProvider.ResourceVersion = "provider-rv"
	podFromProvider.Status.Phase = corev1.PodRunning

	key := newPodUIDKey(k8sPod).String()
	c.knownPods.Store(key, &knownPod{lastPodStatusReceivedFromProvider: podFromProvider})

	var gotResourceVersion string
	c.client.PrependReactor("update", "pods", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		update, ok := action.(core.UpdateAction)
		if !ok {
			return false, nil, nil
		}
		updatedPod, ok := update.GetObject().(*corev1.Pod)
		if !ok {
			t.Fatalf("expected pod object, got %T", update.GetObject())
		}
		gotResourceVersion = updatedPod.ResourceVersion
		return false, nil, nil
	})

	err := c.updatePodStatus(ctx, podFromKubernetes, key)
	assert.Check(t, is.Nil(err))
	assert.Check(t, is.Equal(gotResourceVersion, podFromKubernetes.ResourceVersion))
}

// TestUpdatePodStatusRejectsZeroResourceVersion replicates the apiserver error:
//
//	metadata.resourceVersion: Invalid value: 0: must be specified for an update
//
// This validation has existed since Kubernetes 1.3 — the generic registry Store.Update rejects
// resourceVersion="0" (integer 0 after parsing) for any update, including UpdateStatus.
// The reactor simulates that validation. With the fix at node/pod.go:252 the test passes
// because the Kubernetes ResourceVersion ("123") is copied onto the provider pod before the
// UpdateStatus call. To observe the error locally, temporarily comment out line 252 and re-run
// this test — it will fail with the simulated validation error.
func TestUpdatePodStatusRejectsZeroResourceVersion(t *testing.T) {
	ctx := context.Background()
	c := newTestController()

	k8sPod := &corev1.Pod{}
	k8sPod.Namespace = "default"
	k8sPod.Name = "nginx"
	k8sPod.ResourceVersion = "123"
	k8sPod.Spec = newPodSpec()

	fk8s := fake.NewClientset(k8sPod)
	c.client = fk8s
	c.PodController.client = fk8s.CoreV1()

	podFromKubernetes := k8sPod.DeepCopy()

	// Simulate what the provider returns: ResourceVersion "0" (the pre-fix state that
	// triggered the 1.34 apiserver rejection).
	podFromProvider := k8sPod.DeepCopy()
	podFromProvider.ResourceVersion = "0"
	podFromProvider.Status.Phase = corev1.PodRunning

	key := newPodUIDKey(k8sPod).String()
	c.knownPods.Store(key, &knownPod{lastPodStatusReceivedFromProvider: podFromProvider})

	// Reactor that mirrors the 1.34 apiserver: reject any UpdateStatus where
	// metadata.resourceVersion is "0" or empty.
	c.client.PrependReactor("update", "pods", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		update, ok := action.(core.UpdateAction)
		if !ok {
			return false, nil, nil
		}
		updatedPod, ok := update.GetObject().(*corev1.Pod)
		if !ok {
			return false, nil, nil
		}
		rv := updatedPod.ResourceVersion
		if rv == "0" || rv == "" {
			return true, nil, errors.NewInvalid(
				schema.GroupKind{Group: "", Kind: "Pod"},
				updatedPod.Name,
				field.ErrorList{
					field.Invalid(
						field.NewPath("metadata").Child("resourceVersion"),
						rv,
						"must be specified for an update",
					),
				},
			)
		}
		return false, nil, nil
	})

	err := c.updatePodStatus(ctx, podFromKubernetes, key)
	assert.Check(t, is.Nil(err), "expected no error: fix at node/pod.go:252 should copy the Kubernetes ResourceVersion onto the provider pod before UpdateStatus")
}

// TestUpdatePodStatusFromSyncProviderKeepsMetadata covers a provider that implements only
// GetPodStatus. syncProviderWrapper puts the status it reports on a copy of the pod taken from the
// informer before it asked, so by the time updatePodStatus writes, the pod in Kubernetes can carry
// labels and annotations that copy lacks. The pods/status subresource keeps the labels and
// annotations of the pod it is sent, so writing the copy would revert them.
func TestUpdatePodStatusFromSyncProviderKeepsMetadata(t *testing.T) {
	ctx := context.Background()
	c := newTestController()
	c.provider = &syncProviderWrapper{
		PodUIDLifecycleHandler: &uidProviderWrapper{PodLifecycleHandler: newSyncMockProvider()},
	}

	k8sPod := &corev1.Pod{}
	k8sPod.Namespace = "default"
	k8sPod.Name = "nginx"
	k8sPod.ResourceVersion = "124"
	k8sPod.Labels = map[string]string{"app": "nginx", "role": "leader"}
	k8sPod.Annotations = map[string]string{"controller.kubernetes.io/pod-deletion-cost": "1000"}
	k8sPod.Spec = newPodSpec()

	fk8s := fake.NewClientset(k8sPod)
	c.client = fk8s
	c.PodController.client = fk8s.CoreV1()

	// The copy syncProviderWrapper took before the label was added and the annotation changed.
	podFromProvider := k8sPod.DeepCopy()
	podFromProvider.ResourceVersion = "123"
	podFromProvider.Labels = map[string]string{"app": "nginx"}
	podFromProvider.Annotations = map[string]string{"controller.kubernetes.io/pod-deletion-cost": "201"}
	podFromProvider.Status.Phase = corev1.PodRunning

	key := newPodUIDKey(k8sPod).String()
	c.knownPods.Store(key, &knownPod{lastPodStatusReceivedFromProvider: podFromProvider})

	err := c.updatePodStatus(ctx, k8sPod.DeepCopy(), key)
	assert.NilError(t, err)

	got, err := c.client.CoreV1().Pods(k8sPod.Namespace).Get(ctx, k8sPod.Name, v1.GetOptions{})
	assert.NilError(t, err)
	assert.Check(t, is.Equal(got.Status.Phase, corev1.PodRunning))
	assert.Check(t, is.DeepEqual(got.Labels, k8sPod.Labels))
	assert.Check(t, is.DeepEqual(got.Annotations, k8sPod.Annotations))
}

func TestReCreatePodRace(t *testing.T) {
	ctx := context.Background()
	c := newTestController()
	pod := &corev1.Pod{}
	pod.Namespace = "default"
	pod.Name = "nginx"
	pod.Spec = newPodSpec()
	pod.UID = "aaaaa"
	podCopy := pod.DeepCopy()
	podCopy.UID = "bbbbb"

	// test conflict
	fk8s := &fake.Clientset{}
	c.client = fk8s
	c.PodController.client = fk8s.CoreV1()
	key := newPodUIDKey(pod).String()
	c.knownPods.Store(key, &knownPod{lastPodStatusReceivedFromProvider: podCopy})
	c.deletePodsFromKubernetes.Enqueue(ctx, key)
	if err := c.podsInformer.Informer().GetStore().Add(pod); err != nil {
		t.Fatal(err)
	}
	c.client.AddReactor("delete", "pods", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		name := action.(core.DeleteAction).GetName()
		t.Logf("deleted pod %s", name)
		return true, nil, errors.NewConflict(schema.GroupResource{Group: "", Resource: "pods"}, "nginx", fmt.Errorf("test conflict"))
	})
	c.client.AddReactor("get", "pods", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		name := action.(core.GetAction).GetName()
		t.Logf("get pod %s", name)
		return true, podCopy, nil
	})

	err := c.deletePodsFromKubernetesHandler(ctx, key)
	if err != nil {
		t.Error("Failed")
	}
	p, err := c.client.CoreV1().Pods(podCopy.Namespace).Get(ctx, podCopy.Name, v1.GetOptions{})
	if err != nil {
		t.Fatalf("Pod not exist, %v", err)
	}
	if p.UID != podCopy.UID {
		t.Errorf("Desired uid: %v, get: %v", podCopy.UID, p.UID)
	}
	t.Log("pod conflict test success")

	// test not found
	c = newTestController()
	fk8s = &fake.Clientset{}
	c.client = fk8s
	c.knownPods.Store(key, &knownPod{lastPodStatusReceivedFromProvider: podCopy})
	c.deletePodsFromKubernetes.Enqueue(ctx, key)
	if err = c.podsInformer.Informer().GetStore().Add(pod); err != nil {
		t.Fatal(err)
	}
	c.client.AddReactor("delete", "pods", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		name := action.(core.DeleteAction).GetName()
		t.Logf("deleted pod %s", name)
		return true, nil, errors.NewNotFound(schema.GroupResource{Group: "", Resource: "pods"}, "nginx")
	})

	c.client.AddReactor("get", "pods", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		name := action.(core.GetAction).GetName()
		t.Logf("get pod %s", name)
		return true, nil, errors.NewNotFound(schema.GroupResource{Group: "", Resource: "pods"}, "nginx")
	})

	err = c.deletePodsFromKubernetesHandler(ctx, key)
	if err != nil {
		t.Error("Failed")
	}
	_, err = c.client.CoreV1().Pods(podCopy.Namespace).Get(ctx, podCopy.Name, v1.GetOptions{})
	if err == nil {
		t.Log("delete success")
		return
	}
	if !errors.IsNotFound(err) {
		t.Fatal("Desired pod not exist")
	}
	t.Log("pod not found test success")

	// test uid not equal before query
	c = newTestController()
	fk8s = &fake.Clientset{}
	c.client = fk8s
	c.knownPods.Store(key, &knownPod{lastPodStatusReceivedFromProvider: podCopy})
	c.deletePodsFromKubernetes.Enqueue(ctx, key)
	// add new pod
	if err = c.podsInformer.Informer().GetStore().Add(podCopy); err != nil {
		t.Fatal(err)
	}
	c.client.AddReactor("delete", "pods", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		name := action.(core.DeleteAction).GetName()
		t.Logf("deleted pod %s", name)
		return true, nil, errors.NewNotFound(schema.GroupResource{Group: "", Resource: "pods"}, "nginx")
	})

	c.client.AddReactor("get", "pods", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		name := action.(core.GetAction).GetName()
		t.Logf("get pod %s", name)
		return true, nil, errors.NewNotFound(schema.GroupResource{Group: "", Resource: "pods"}, "nginx")
	})

	err = c.deletePodsFromKubernetesHandler(ctx, key)
	if err != nil {
		t.Error("Failed")
	}
	_, err = c.client.CoreV1().Pods(podCopy.Namespace).Get(ctx, podCopy.Name, v1.GetOptions{})
	if err == nil {
		t.Log("delete success")
		return
	}
	if !errors.IsNotFound(err) {
		t.Fatal("Desired pod not exist")
	}
	t.Log("pod uid conflict test success")
}

func TestDeleteRecreatedPodCleansUpOldUID(t *testing.T) {
	ctx := context.Background()
	oldPod := &corev1.Pod{ObjectMeta: v1.ObjectMeta{Namespace: "default", Name: "nginx", UID: "old"}}
	newPod := oldPod.DeepCopy()
	newPod.UID = "new"
	key := newPodUIDKey(oldPod).String()
	lookupErr := fmt.Errorf("lookup failed")
	deleteErr := fmt.Errorf("delete failed")
	notFound := errdefs.NotFoundf("pod not found")

	for _, tt := range []struct {
		name        string
		legacy      bool
		missing     bool
		sync        bool
		pod         *corev1.Pod
		getErr      error
		deleteErr   error
		wantErr     error
		wantLookups int
		wantDeletes int
	}{
		{name: "delete old incarnation", pod: oldPod, wantLookups: 1, wantDeletes: 1},
		{name: "delete via synchronous wrapper", sync: true, pod: oldPod, wantLookups: 1, wantDeletes: 1},
		{name: "synchronous wrapper delete error", sync: true, pod: oldPod, deleteErr: deleteErr, wantErr: deleteErr, wantLookups: 1, wantDeletes: 1},
		{name: "legacy provider", legacy: true},
		{name: "missing kubernetes pod", missing: true},
		{name: "lookup not found", getErr: notFound, wantLookups: 1},
		{name: "lookup nil", wantLookups: 1},
		{name: "lookup error", pod: oldPod, getErr: lookupErr, wantErr: lookupErr, wantLookups: 1},
		{name: "delete not found", pod: oldPod, deleteErr: notFound, wantLookups: 1, wantDeletes: 1},
		{name: "delete error", pod: oldPod, deleteErr: deleteErr, wantErr: deleteErr, wantLookups: 1, wantDeletes: 1},
		{name: "provider returns replacement", pod: newPod, wantLookups: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider := &deletionUIDProvider{pod: tt.pod, getErr: tt.getErr, deleteErr: tt.deleteErr}
			c := newTestController(func(cfg *PodControllerConfig) {
				if !tt.legacy {
					cfg.Provider = UIDBasedProvider(provider)
				}
			})
			if !tt.missing {
				assert.NilError(t, c.podsInformer.Informer().GetStore().Add(newPod))
			}
			if tt.sync {
				c.provider = &syncProviderWrapper{PodUIDLifecycleHandler: c.provider, notify: func(*corev1.Pod) {}}
			}

			err := c.deletePodsFromKubernetesHandler(ctx, key)
			if tt.name == "provider returns replacement" {
				assert.Assert(t, err != nil)
			} else if tt.wantErr != nil {
				assert.Assert(t, stderrors.Is(err, tt.wantErr), "got error %v", err)
			} else {
				assert.NilError(t, err)
			}
			assert.Equal(t, len(provider.lookups), tt.wantLookups)
			if tt.wantLookups > 0 {
				assert.DeepEqual(t, provider.lookups[0], newPodUIDKey(oldPod))
			}
			assert.Equal(t, len(provider.deleted), tt.wantDeletes)
			if tt.wantDeletes > 0 {
				assert.DeepEqual(t, provider.deleted[0], oldPod)
			}
			assert.Equal(t, len(c.client.Actions()), 0)
		})
	}
}

func TestUpdatePodStatusWithNilProviderStatus(t *testing.T) {
	ctx := context.Background()
	c := newTestController()
	pod := &corev1.Pod{}
	pod.Namespace = "default"
	pod.Name = "nginx"
	pod.Spec = newPodSpec()

	fk8s := fake.NewClientset(pod)
	c.client = fk8s
	c.PodController.client = fk8s.CoreV1()

	key := newPodUIDKey(pod).String()

	// Store a known pod with default values
	// This simulates the case where a known pod exists but hasn't been fully hydrated from the provider
	c.knownPods.Store(key, &knownPod{})

	err := c.updatePodStatus(ctx, pod, key)
	if err != nil {
		t.Fatalf("Expected updatePodStatus to return nil when lastPodStatusReceivedFromProvider is nil, got error: %v", err)
	}

	// Verify that the pod still exists in the client (no deletion occurred)
	existingPod, err := c.client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, v1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected pod to still exist, got error: %v", err)
	}
	if existingPod == nil {
		t.Fatal("Expected pod to still exist, but it was nil")
	}

	t.Log("Successfully handled nil lastPodStatusReceivedFromProvider case")
}

// TestDeletedPodsMapCleansUpOnSyncProvider is a test for #1045:
// the deletedPods map in syncProviderWrapper leaked one entry per pod deletion.
func TestDeletedPodsMapCleansUpOnSyncProvider(t *testing.T) {
	ctx := context.Background()

	lister := kubeinformers.NewSharedInformerFactory(fake.NewClientset(), 0).Core().V1().Pods().Lister()
	wrapper := &syncProviderWrapper{}
	pc := &PodController{provider: wrapper, podsLister: lister}

	const key = "default/any-pod/any-uid"
	wrapper.deletedPods.Store(key, struct{}{})

	if err := pc.deletePodsFromKubernetesHandler(ctx, key); err != nil {
		t.Fatal(err)
	}

	_, stillExists := wrapper.deletedPods.Load(key)
	assert.Assert(t, !stillExists)
}

func newPodSpec() corev1.PodSpec {
	return corev1.PodSpec{
		Containers: []corev1.Container{
			{
				Name:  "nginx",
				Image: "nginx:1.15.12",
				Ports: []corev1.ContainerPort{
					{
						ContainerPort: 443,
						Protocol:      "tcp",
					},
				},
			},
		},
	}
}
