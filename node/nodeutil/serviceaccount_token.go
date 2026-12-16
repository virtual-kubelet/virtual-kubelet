package nodeutil

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/log"
	authenticationv1 "k8s.io/api/authentication/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
)

// The defaults used by a ServiceAccountTokenManager, which are the ones of the kubelet.
const (
	// DefaultServiceAccountTokenMaxAge is the age after which a cached token is refreshed, whatever its lifetime.
	DefaultServiceAccountTokenMaxAge = 24 * time.Hour
	// DefaultServiceAccountTokenPrunePeriod is the minimum time between two passes removing expired tokens from the cache.
	DefaultServiceAccountTokenPrunePeriod = time.Minute
)

// ServiceAccountTokenManager requests service account tokens from the TokenRequest API and caches them until
// they need to be refreshed, the same way the kubelet manages the tokens it projects into pods.
//
// Kubernetes no longer creates secrets holding service account tokens. A pod gets its token from a projected
// volume with a serviceAccountToken source, such as the kube-api-access volume added by the ServiceAccount
// admission plugin, and the node running the pod is expected to request that token.
// Providers can use a ServiceAccountTokenManager to do so.
//
// A ServiceAccountTokenManager is safe for concurrent use. It must be created with NewServiceAccountTokenManager.
type ServiceAccountTokenManager struct {
	client corev1client.ServiceAccountsGetter

	maxAge      time.Duration
	prunePeriod time.Duration

	mu        sync.Mutex
	cache     map[string]*authenticationv1.TokenRequest
	nextPrune time.Time
}

// ServiceAccountTokenManagerOpt is a functional option used to configure a ServiceAccountTokenManager.
type ServiceAccountTokenManagerOpt func(*ServiceAccountTokenManager)

// WithServiceAccountTokenMaxAge sets the age after which a cached token is refreshed, whatever its lifetime.
// A token is refreshed earlier if 80% of its lifetime has passed.
//
// If d is not positive, DefaultServiceAccountTokenMaxAge is used.
func WithServiceAccountTokenMaxAge(d time.Duration) ServiceAccountTokenManagerOpt {
	return func(m *ServiceAccountTokenManager) {
		m.maxAge = d
	}
}

// WithServiceAccountTokenPrunePeriod sets the minimum time between two passes removing expired tokens from the cache.
//
// If d is not positive, DefaultServiceAccountTokenPrunePeriod is used.
func WithServiceAccountTokenPrunePeriod(d time.Duration) ServiceAccountTokenManagerOpt {
	return func(m *ServiceAccountTokenManager) {
		m.prunePeriod = d
	}
}

// NewServiceAccountTokenManager creates a ServiceAccountTokenManager which requests tokens with the passed in client.
//
// The client needs to be allowed to create serviceaccounts/token. The Node authorizer allows a client authenticated
// as the node, in the system:nodes group, to do so for the service accounts of the pods bound to the node.
func NewServiceAccountTokenManager(client corev1client.ServiceAccountsGetter, opts ...ServiceAccountTokenManagerOpt) *ServiceAccountTokenManager {
	m := &ServiceAccountTokenManager{
		client: client,
		cache:  make(map[string]*authenticationv1.TokenRequest),
	}
	for _, o := range opts {
		o(m)
	}

	if m.maxAge <= 0 {
		m.maxAge = DefaultServiceAccountTokenMaxAge
	}
	if m.prunePeriod <= 0 {
		m.prunePeriod = DefaultServiceAccountTokenPrunePeriod
	}
	return m
}

// GetServiceAccountToken returns a token for the service account with the passed in namespace and name, as
// described by the passed in token request.
//
// The token from an earlier call with the same namespace, name and token request is returned until 80% of its
// lifetime has passed or it reaches the maximum age, 24 hours by default, whichever comes first. After that a new
// token is requested and, if that request fails, the cached token is returned for as long as it has not expired.
//
// Use PodServiceAccountTokenRequest to create the token request for a projected service account token volume source.
func (m *ServiceAccountTokenManager) GetServiceAccountToken(ctx context.Context, namespace, name string, tr *authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error) {
	key := serviceAccountTokenKey(namespace, name, tr)

	cached, ok := m.get(key)
	if ok && !m.requiresRefresh(cached) {
		return cached.DeepCopy(), nil
	}

	newTR, err := m.client.ServiceAccounts(namespace).CreateToken(ctx, name, tr, metav1.CreateOptions{})
	if err != nil {
		switch {
		case !ok:
			return nil, fmt.Errorf("error requesting token for service account %s/%s: %w", namespace, name, err)
		case tokenExpired(cached):
			return nil, fmt.Errorf("error refreshing expired token for service account %s/%s: %w", namespace, name, err)
		default:
			log.G(ctx).WithError(err).WithFields(log.Fields{
				"namespace":      namespace,
				"serviceAccount": name,
				"expiration":     cached.Status.ExpirationTimestamp.Time,
			}).Warn("Error refreshing service account token, using the cached token until it expires")
			return cached.DeepCopy(), nil
		}
	}

	m.set(key, newTR)
	return newTR.DeepCopy(), nil
}

// DeleteServiceAccountTokens removes the cached tokens bound to the pod with the passed in UID.
//
// Call it once the pod is deleted, for example from DeletePod, so its tokens do not stay in the cache until they expire.
func (m *ServiceAccountTokenManager) DeleteServiceAccountTokens(podUID types.UID) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for key, tr := range m.cache {
		if ref := tr.Spec.BoundObjectRef; ref != nil && ref.UID == podUID {
			delete(m.cache, key)
		}
	}
}

func (m *ServiceAccountTokenManager) get(key string) (*authenticationv1.TokenRequest, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	tr, ok := m.cache[key]
	return tr, ok
}

func (m *ServiceAccountTokenManager) set(key string, tr *authenticationv1.TokenRequest) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.cache[key] = tr

	// Remove the expired tokens of pods that were deleted without calling DeleteServiceAccountTokens.
	now := time.Now()
	if now.Before(m.nextPrune) {
		return
	}
	m.nextPrune = now.Add(m.prunePeriod)
	for k, cached := range m.cache {
		if tokenExpired(cached) {
			delete(m.cache, k)
		}
	}
}

func tokenExpired(tr *authenticationv1.TokenRequest) bool {
	return time.Now().After(tr.Status.ExpirationTimestamp.Time)
}

// requiresRefresh returns true if the token is older than 80% of its lifetime, or older than the maximum age.
func (m *ServiceAccountTokenManager) requiresRefresh(tr *authenticationv1.TokenRequest) bool {
	if tr.Spec.ExpirationSeconds == nil {
		// The API server always sets the lifetime of the tokens it issues.
		// Without it, the time the token was issued is unknown, so only refresh it once it expired.
		return tokenExpired(tr)
	}

	now := time.Now()
	exp := tr.Status.ExpirationTimestamp.Time
	lifetime := time.Duration(*tr.Spec.ExpirationSeconds) * time.Second
	iat := exp.Add(-lifetime)

	if now.After(iat.Add(m.maxAge)) {
		return true
	}
	return now.After(exp.Add(-lifetime / 5))
}

// serviceAccountTokenKey returns the cache key of a token request.
// The key does not contain the token, so it is safe to log.
func serviceAccountTokenKey(namespace, name string, tr *authenticationv1.TokenRequest) string {
	var exp int64
	if tr.Spec.ExpirationSeconds != nil {
		exp = *tr.Spec.ExpirationSeconds
	}

	var ref authenticationv1.BoundObjectReference
	if tr.Spec.BoundObjectRef != nil {
		ref = *tr.Spec.BoundObjectRef
	}

	return fmt.Sprintf("%q/%q/%#v/%#v/%#v/%q", namespace, name, tr.Spec.Audiences, exp, ref, tr.UID)
}

// PodServiceAccountTokenRequest returns the token request the kubelet makes for a projected service account token
// volume source of the passed in pod: a token bound to the pod, for the audience and lifetime the source sets.
//
// Request it for the service account the pod runs as:
//
//	tr, err := m.GetServiceAccountToken(ctx, pod.Namespace, pod.Spec.ServiceAccountName, PodServiceAccountTokenRequest(pod, source))
func PodServiceAccountTokenRequest(pod *v1.Pod, source *v1.ServiceAccountTokenProjection) *authenticationv1.TokenRequest {
	var audiences []string
	if source.Audience != "" {
		audiences = []string{source.Audience}
	}

	return &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences:         audiences,
			ExpirationSeconds: source.ExpirationSeconds,
			BoundObjectRef: &authenticationv1.BoundObjectReference{
				APIVersion: "v1",
				Kind:       "Pod",
				Name:       pod.Name,
				UID:        pod.UID,
			},
		},
	}
}
