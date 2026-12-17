package nodeutil

import (
	"context"

	"github.com/virtual-kubelet/virtual-kubelet/internal/manager"
	"github.com/virtual-kubelet/virtual-kubelet/internal/podutils"
	v1 "k8s.io/api/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/record"
)

// PopulateEnvironmentVariables resolves the pod's container environments in place, as the
// PodController does before CreatePod, for providers that need them earlier.
// recorder must not be nil.
func PopulateEnvironmentVariables(
	ctx context.Context,
	pod *v1.Pod,
	secrets corev1listers.SecretLister,
	configMaps corev1listers.ConfigMapLister,
	services corev1listers.ServiceLister,
	recorder record.EventRecorder,
) error {
	// No pod lister: resolving an environment never calls GetPods.
	rm, err := manager.NewResourceManager(nil, secrets, configMaps, services)
	if err != nil {
		return err
	}
	return podutils.PopulateEnvironmentVariables(ctx, pod, rm, recorder)
}
