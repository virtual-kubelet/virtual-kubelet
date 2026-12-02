// Copyright © 2026 The virtual-kubelet authors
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
	"fmt"
	"strings"

	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
)

type podUIDKey struct {
	Namespace string
	Name      string
	UID       types.UID
}

func newPodUIDKey(pod *corev1.Pod) podUIDKey {
	return podUIDKey{
		Namespace: pod.Namespace,
		Name:      pod.Name,
		UID:       pod.UID,
	}
}

func objectName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "/" + name
}

func (k podUIDKey) String() string {
	return objectName(k.Namespace, k.Name) + "/" + string(k.UID)
}

func parsePodUIDKey(key string) (podUIDKey, error) {
	idx := strings.LastIndex(key, "/")
	if idx < 0 {
		return podUIDKey{}, fmt.Errorf("invalid pod UID key %q", key)
	}
	namespace, name, err := cache.SplitMetaNamespaceKey(key[:idx])
	if err != nil {
		return podUIDKey{}, err
	}
	return podUIDKey{Namespace: namespace, Name: name, UID: types.UID(key[idx+1:])}, nil
}

// podLifecycleHandler contains the lifecycle methods shared by the legacy and UID-aware APIs.
type podLifecycleHandler interface {
	// CreatePod takes a Kubernetes Pod and deploys it within the provider.
	CreatePod(context.Context, *corev1.Pod) error

	// UpdatePod takes a Kubernetes Pod and updates it within the provider.
	UpdatePod(context.Context, *corev1.Pod) error

	// DeletePod takes a Kubernetes Pod and deletes it from the provider. Once a pod is deleted, the provider is
	// expected to call the NotifyPods callback with a terminal pod status where all the containers are in a terminal
	// state, as well as the pod. DeletePod may be called multiple times for the same pod.
	DeletePod(context.Context, *corev1.Pod) error

	// GetPods retrieves a list of all pods running on the provider (can be cached).
	// The Pods returned are expected to be immutable, and may be accessed
	// concurrently outside of the calling goroutine. Therefore it is recommended
	// to return a version after DeepCopy.
	GetPods(context.Context) ([]*corev1.Pod, error)
}

// PodUIDLifecycleHandler defines the UID-aware provider interface. It shares lifecycle methods with
// PodLifecycleHandler but distinguishes pods recreated with the same namespace and name.
type PodUIDLifecycleHandler interface {
	podLifecycleHandler

	// GetPodByUID retrieves a pod by namespace, name, and UID (can be cached).
	// The Pod returned is expected to be immutable, and may be accessed
	// concurrently outside of the calling goroutine. Therefore it is recommended
	// to return a version after DeepCopy.
	GetPodByUID(ctx context.Context, namespace, name string, uid types.UID) (*corev1.Pod, error)

	// GetPodStatusByUID retrieves the status of a pod by namespace, name, and UID.
	// The PodStatus returned is expected to be immutable, and may be accessed
	// concurrently outside of the calling goroutine. Therefore it is recommended
	// to return a version after DeepCopy.
	GetPodStatusByUID(ctx context.Context, namespace, name string, uid types.UID) (*corev1.PodStatus, error)
}

// uidProviderWrapper preserves compatibility with providers that implement the legacy lookup methods.
type uidProviderWrapper struct {
	PodLifecycleHandler
}

type uidAsyncProviderWrapper struct {
	*uidProviderWrapper
	PodNotifier
}

var _ PodUIDLifecycleHandler = (*uidProviderWrapper)(nil)

func (p *uidProviderWrapper) GetPodByUID(ctx context.Context, namespace, name string, uid types.UID) (*corev1.Pod, error) {
	pod, err := p.GetPod(ctx, namespace, name)
	if err != nil || pod == nil {
		return pod, err
	}
	if pod.UID != "" && pod.UID != uid {
		return nil, errdefs.NotFoundf("provider returned pod %q with UID %q, expected %q", objectName(namespace, name), pod.UID, uid)
	}
	return pod, nil
}

func (p *uidProviderWrapper) GetPodStatusByUID(ctx context.Context, namespace, name string, uid types.UID) (*corev1.PodStatus, error) {
	pod, err := p.GetPod(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	if pod != nil && pod.UID != "" && pod.UID != uid {
		return nil, errdefs.NotFoundf("provider returned pod %q with UID %q, expected %q", objectName(namespace, name), pod.UID, uid)
	}
	return p.GetPodStatus(ctx, namespace, name)
}

type uidBasedProvider struct {
	PodUIDLifecycleHandler
}

type uidBasedAsyncProvider struct {
	*uidBasedProvider
	PodNotifier
}

// UIDBasedProvider adapts a UID-aware provider for PodControllerConfig's legacy Provider field.
// Its legacy GetPod and GetPodStatus methods panic if called; PodController uses the UID-aware methods.
// A provider's PodNotifier is preserved when it implements that interface.
func UIDBasedProvider(p PodUIDLifecycleHandler) PodLifecycleHandler {
	wrapped := &uidBasedProvider{PodUIDLifecycleHandler: p}
	if notifier, ok := p.(PodNotifier); ok {
		return &uidBasedAsyncProvider{uidBasedProvider: wrapped, PodNotifier: notifier}
	}
	return wrapped
}

func (p *uidBasedProvider) GetPod(context.Context, string, string) (*corev1.Pod, error) {
	panic("GetPod should not be called when GetPodByUID is implemented")
}

func (p *uidBasedProvider) GetPodStatus(context.Context, string, string) (*corev1.PodStatus, error) {
	panic("GetPodStatus should not be called when GetPodStatusByUID is implemented")
}
