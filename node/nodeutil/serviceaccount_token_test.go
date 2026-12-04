package nodeutil

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	authenticationv1 "k8s.io/api/authentication/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	testingclock "k8s.io/utils/clock/testing"
)

// fakeTokenAPI serves the TokenRequest API of a fake clientset, issuing tokens numbered in the order they are requested.
type fakeTokenAPI struct {
	clock *testingclock.FakeClock
	// requests holds the token requests received, in order.
	requests []*authenticationv1.TokenRequest
	// err, when set, is returned instead of issuing a token.
	err error
}

func newTestServiceAccountTokenManager() (*ServiceAccountTokenManager, *fakeTokenAPI) {
	api := &fakeTokenAPI{clock: testingclock.NewFakeClock(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))}

	client := fake.NewClientset()
	client.PrependReactor("create", "serviceaccounts", func(action ktesting.Action) (bool, runtime.Object, error) {
		create := action.(ktesting.CreateAction)
		if create.GetSubresource() != "token" {
			return false, nil, nil
		}
		if api.err != nil {
			return true, nil, api.err
		}

		req := create.GetObject().(*authenticationv1.TokenRequest)
		api.requests = append(api.requests, req.DeepCopy())

		tr := req.DeepCopy()
		// Like the API server, default the lifetime to an hour and report it in the response.
		if tr.Spec.ExpirationSeconds == nil {
			tr.Spec.ExpirationSeconds = new(int64(3600))
		}
		tr.Status = authenticationv1.TokenRequestStatus{
			Token:               fmt.Sprintf("token-%d", len(api.requests)),
			ExpirationTimestamp: metav1.NewTime(api.clock.Now().Add(time.Duration(*tr.Spec.ExpirationSeconds) * time.Second)),
		}
		return true, tr, nil
	})

	m := NewServiceAccountTokenManager(client.CoreV1())
	m.clock = api.clock
	return m, api
}

func newTokenTestPod(name string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID(name + "-uid")},
		Spec:       v1.PodSpec{ServiceAccountName: "default"},
	}
}

func getPodToken(ctx context.Context, t *testing.T, m *ServiceAccountTokenManager, pod *v1.Pod, source *v1.ServiceAccountTokenProjection) string {
	t.Helper()
	tr, err := m.GetServiceAccountToken(ctx, pod.Namespace, pod.Spec.ServiceAccountName, PodServiceAccountTokenRequest(pod, source))
	assert.NilError(t, err)
	return tr.Status.Token
}

// TestPodServiceAccountTokenRequest checks that the token request for a projected service account token volume
// source is the one the kubelet makes: bound to the pod, for the audience and lifetime of the source.
func TestPodServiceAccountTokenRequest(t *testing.T) {
	pod := newTokenTestPod("nginx")

	tr := PodServiceAccountTokenRequest(pod, &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3607))})
	assert.Check(t, is.DeepEqual(tr, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: new(int64(3607)),
			BoundObjectRef:    &authenticationv1.BoundObjectReference{APIVersion: "v1", Kind: "Pod", Name: "nginx", UID: pod.UID},
		},
	}))

	tr = PodServiceAccountTokenRequest(pod, &v1.ServiceAccountTokenProjection{Path: "vault-token", Audience: "vault"})
	assert.Check(t, is.DeepEqual(tr.Spec.Audiences, []string{"vault"}))
	assert.Check(t, is.Nil(tr.Spec.ExpirationSeconds))
}

// TestServiceAccountTokenManagerRequestsPodToken checks that the token request made for a pod reaches the
// TokenRequest API for the service account of the pod.
func TestServiceAccountTokenManagerRequestsPodToken(t *testing.T) {
	ctx := context.Background()
	m, api := newTestServiceAccountTokenManager()
	pod := newTokenTestPod("nginx")
	source := &v1.ServiceAccountTokenProjection{Path: "token", Audience: "vault", ExpirationSeconds: new(int64(600))}

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-1"))
	assert.Assert(t, is.Len(api.requests, 1))
	assert.Check(t, is.DeepEqual(api.requests[0], PodServiceAccountTokenRequest(pod, source)))
}

// TestServiceAccountTokenManagerCachesToken checks that a token is requested once, and then returned from the
// cache until 80% of its lifetime has passed.
func TestServiceAccountTokenManagerCachesToken(t *testing.T) {
	ctx := context.Background()
	m, api := newTestServiceAccountTokenManager()
	pod := newTokenTestPod("nginx")
	source := &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3600))}

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-1"))

	api.clock.Step(48 * time.Minute)
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-1"))
	assert.Check(t, is.Len(api.requests, 1))

	api.clock.Step(time.Second)
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-2"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-2"))
	assert.Check(t, is.Len(api.requests, 2))
}

// TestServiceAccountTokenManagerRefreshesDayOldToken checks that a token is refreshed once it is 24 hours old,
// even if it lives longer.
func TestServiceAccountTokenManagerRefreshesDayOldToken(t *testing.T) {
	ctx := context.Background()
	m, api := newTestServiceAccountTokenManager()
	pod := newTokenTestPod("nginx")
	source := &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(7 * 24 * 60 * 60))}

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-1"))

	api.clock.Step(24 * time.Hour)
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-1"))

	api.clock.Step(time.Second)
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-2"))
}

// TestServiceAccountTokenManagerRefreshesTokenWithoutLifetime checks that a token issued without its lifetime,
// which the API server always sets, is refreshed once it expired.
func TestServiceAccountTokenManagerRefreshesTokenWithoutLifetime(t *testing.T) {
	m, api := newTestServiceAccountTokenManager()
	tr := &authenticationv1.TokenRequest{
		Status: authenticationv1.TokenRequestStatus{Token: "token", ExpirationTimestamp: metav1.NewTime(api.clock.Now().Add(time.Hour))},
	}

	api.clock.Step(time.Hour)
	assert.Check(t, !m.requiresRefresh(tr))

	api.clock.Step(time.Second)
	assert.Check(t, m.requiresRefresh(tr))
}

// TestServiceAccountTokenManagerCachesTokensPerRequest checks that tokens for different pods, audiences or
// lifetimes are cached separately.
func TestServiceAccountTokenManagerCachesTokensPerRequest(t *testing.T) {
	ctx := context.Background()
	m, api := newTestServiceAccountTokenManager()
	nginx := newTokenTestPod("nginx")
	redis := newTokenTestPod("redis")
	kubeAPI := &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3607))}
	vault := &v1.ServiceAccountTokenProjection{Path: "vault-token", Audience: "vault", ExpirationSeconds: new(int64(3607))}
	shortLived := &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(600))}

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, kubeAPI), "token-1"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, vault), "token-2"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, shortLived), "token-3"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, redis, kubeAPI), "token-4"))

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, kubeAPI), "token-1"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, vault), "token-2"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, shortLived), "token-3"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, redis, kubeAPI), "token-4"))
	assert.Check(t, is.Len(api.requests, 4))
}

// TestServiceAccountTokenManagerKeepsTokenWhenRefreshFails checks that the cached token is returned while it is
// still valid if refreshing it fails, and that the refresh is retried on the next call.
func TestServiceAccountTokenManagerKeepsTokenWhenRefreshFails(t *testing.T) {
	ctx := context.Background()
	m, api := newTestServiceAccountTokenManager()
	pod := newTokenTestPod("nginx")
	source := &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3600))}

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-1"))

	api.err = apierrors.NewServiceUnavailable("etcd is down")
	api.clock.Step(59 * time.Minute)
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-1"))

	api.err = nil
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-2"))
}

// TestServiceAccountTokenManagerFailsWhenExpiredTokenRefreshFails checks that an expired token is never returned.
func TestServiceAccountTokenManagerFailsWhenExpiredTokenRefreshFails(t *testing.T) {
	ctx := context.Background()
	m, api := newTestServiceAccountTokenManager()
	pod := newTokenTestPod("nginx")
	source := &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3600))}

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, pod, source), "token-1"))

	api.err = apierrors.NewServiceUnavailable("etcd is down")
	api.clock.Step(time.Hour + time.Second)
	_, err := m.GetServiceAccountToken(ctx, pod.Namespace, pod.Spec.ServiceAccountName, PodServiceAccountTokenRequest(pod, source))
	assert.Check(t, apierrors.IsServiceUnavailable(err), "unexpected error: %v", err)
}

// TestServiceAccountTokenManagerRequestError checks that the error of a failed first request is returned, so that
// callers can tell why it failed.
func TestServiceAccountTokenManagerRequestError(t *testing.T) {
	ctx := context.Background()
	m, api := newTestServiceAccountTokenManager()
	pod := newTokenTestPod("nginx")

	api.err = apierrors.NewNotFound(schema.GroupResource{Resource: "serviceaccounts"}, "default")
	_, err := m.GetServiceAccountToken(ctx, pod.Namespace, pod.Spec.ServiceAccountName, PodServiceAccountTokenRequest(pod, &v1.ServiceAccountTokenProjection{Path: "token"}))
	assert.Check(t, apierrors.IsNotFound(err), "unexpected error: %v", err)
	assert.Check(t, is.ErrorContains(err, "default/default"))
}

// TestServiceAccountTokenManagerReturnsCopy checks that modifying a returned token request does not modify the cache.
func TestServiceAccountTokenManagerReturnsCopy(t *testing.T) {
	ctx := context.Background()
	m, _ := newTestServiceAccountTokenManager()
	pod := newTokenTestPod("nginx")
	tr := PodServiceAccountTokenRequest(pod, &v1.ServiceAccountTokenProjection{Path: "token"})

	// The first call returns the token it requested, the next ones the cached token.
	for range 3 {
		got, err := m.GetServiceAccountToken(ctx, pod.Namespace, pod.Spec.ServiceAccountName, tr)
		assert.NilError(t, err)
		assert.Check(t, is.Equal(got.Status.Token, "token-1"))
		got.Status.Token = "modified"
	}
}

// TestServiceAccountTokenManagerDeleteServiceAccountTokens checks that deleting the tokens of a pod removes all
// of its tokens from the cache, and only those.
func TestServiceAccountTokenManagerDeleteServiceAccountTokens(t *testing.T) {
	ctx := context.Background()
	m, _ := newTestServiceAccountTokenManager()
	nginx := newTokenTestPod("nginx")
	redis := newTokenTestPod("redis")
	kubeAPI := &v1.ServiceAccountTokenProjection{Path: "token"}
	vault := &v1.ServiceAccountTokenProjection{Path: "vault-token", Audience: "vault"}

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, kubeAPI), "token-1"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, vault), "token-2"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, redis, kubeAPI), "token-3"))

	m.DeleteServiceAccountTokens(nginx.UID)
	assert.Check(t, is.Len(m.cache, 1))

	assert.Check(t, is.Equal(getPodToken(ctx, t, m, redis, kubeAPI), "token-3"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, kubeAPI), "token-4"))
	assert.Check(t, is.Equal(getPodToken(ctx, t, m, nginx, vault), "token-5"))
}

// TestServiceAccountTokenManagerPrunesExpiredTokens checks that the expired tokens of pods the manager is not asked
// about anymore are removed from the cache.
func TestServiceAccountTokenManagerPrunesExpiredTokens(t *testing.T) {
	ctx := context.Background()
	m, api := newTestServiceAccountTokenManager()
	nginx := newTokenTestPod("nginx")
	redis := newTokenTestPod("redis")
	shortLived := &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(600))}
	longLived := &v1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3600))}

	getPodToken(ctx, t, m, nginx, shortLived)
	getPodToken(ctx, t, m, nginx, longLived)

	api.clock.Step(10*time.Minute + time.Second)
	getPodToken(ctx, t, m, redis, longLived)

	assert.Check(t, is.Len(m.cache, 2))
	_, ok := m.cache[serviceAccountTokenKey(nginx.Namespace, nginx.Spec.ServiceAccountName, PodServiceAccountTokenRequest(nginx, shortLived))]
	assert.Check(t, !ok, "expired token was not pruned")
}
