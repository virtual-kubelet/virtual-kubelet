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
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	"github.com/virtual-kubelet/virtual-kubelet/internal/queue"

	"github.com/google/go-cmp/cmp"
	pkgerrors "github.com/pkg/errors"
	"github.com/virtual-kubelet/virtual-kubelet/internal/podutils"
	"github.com/virtual-kubelet/virtual-kubelet/log"
	"github.com/virtual-kubelet/virtual-kubelet/trace"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/tools/cache"
)

const (
	podStatusReasonProviderFailed = "ProviderFailed"
	podEventCreateFailed          = "ProviderCreateFailed"
	podEventCreateSuccess         = "ProviderCreateSuccess"
	podEventDeleteFailed          = "ProviderDeleteFailed"
	podEventDeleteSuccess         = "ProviderDeleteSuccess"
	podEventUpdateFailed          = "ProviderUpdateFailed"
	podEventUpdateSuccess         = "ProviderUpdateSuccess"

	// 151 milliseconds is just chosen as a small prime number to retry between
	// attempts to get a notification from the provider to VK
	notificationRetryPeriod = 151 * time.Millisecond
)

func addPodAttributes(ctx context.Context, span trace.Span, pod *corev1.Pod) context.Context {
	return span.WithFields(ctx, log.Fields{
		"uid":       string(pod.GetUID()),
		"namespace": pod.GetNamespace(),
		"name":      pod.GetName(),
		"phase":     string(pod.Status.Phase),
		"reason":    pod.Status.Reason,
	})
}

func (pc *PodController) getPodByUID(ctx context.Context, namespace, name string, uid types.UID) (*corev1.Pod, error) {
	pod, err := pc.podsLister.Pods(namespace).Get(name)
	switch {
	case errors.IsNotFound(err):
		return nil, errdefs.NotFoundf("pod %q not found: %w", objectName(namespace, name), err)
	case err != nil:
		return nil, err
	case pod.UID != uid:
		return nil, errdefs.NotFoundf("pod %q UID does not match (expected %q, got %q)", objectName(namespace, name), uid, pod.UID)
	}
	return pod, nil
}

func (pc *PodController) createOrUpdatePod(ctx context.Context, pod *corev1.Pod) error {

	ctx, span := trace.StartSpan(ctx, "createOrUpdatePod")
	defer span.End()
	addPodAttributes(ctx, span, pod)

	ctx = span.WithFields(ctx, log.Fields{
		"pod":       pod.GetName(),
		"namespace": pod.GetNamespace(),
	})

	if !pc.skipDownwardAPIResolution {
		// We do this so we don't mutate the pod from the informer cache
		pod = pod.DeepCopy()
		if err := podutils.PopulateEnvironmentVariables(ctx, pod, pc.resourceManager, pc.recorder); err != nil {
			span.SetStatus(err)
			return err
		}
	}

	// We have to use a  different pod that we pass to the provider than the one that gets used in handleProviderError
	// because the provider  may manipulate the pod in a separate goroutine while we were doing work
	podForProvider := pod.DeepCopy()

	// Check if the pod is already known by the provider.
	// NOTE: Some providers return a non-nil error in their GetPod implementation when the pod is not found while some other don't.
	// Hence, we ignore the error and just act upon the pod if it is non-nil (meaning that the provider still knows about the pod).
	if podFromProvider, _ := pc.provider.GetPodByUID(ctx, pod.Namespace, pod.Name, pod.UID); podFromProvider != nil {
		podsEqualForProvider := podsEqual
		if !pc.skipDownwardAPIResolution {
			podsEqualForProvider = podsEqualWithResolvedEnvs
		}
		if !podsEqualForProvider(podFromProvider, podForProvider) {
			log.G(ctx).Debugf("Pod %s exists, updating pod in provider", podFromProvider.Name)
			if origErr := pc.provider.UpdatePod(ctx, podForProvider); origErr != nil {
				pc.handleProviderError(ctx, span, origErr, pod)
				pc.recorder.Event(pod, corev1.EventTypeWarning, podEventUpdateFailed, origErr.Error())

				return origErr
			}
			log.G(ctx).Info("Updated pod in provider")
			pc.recorder.Event(pod, corev1.EventTypeNormal, podEventUpdateSuccess, "Update pod in provider successfully")

		}
	} else {
		if origErr := pc.provider.CreatePod(ctx, podForProvider); origErr != nil {
			pc.handleProviderError(ctx, span, origErr, pod)
			pc.recorder.Event(pod, corev1.EventTypeWarning, podEventCreateFailed, origErr.Error())
			return origErr
		}
		log.G(ctx).Info("Created pod in provider")
		pc.recorder.Event(pod, corev1.EventTypeNormal, podEventCreateSuccess, "Create pod in provider successfully")
	}
	return nil
}

// podsEqual checks if two pods are equal according to the fields we know that are allowed
// to be modified after startup time.
func podsEqual(pod1, pod2 *corev1.Pod) bool {
	// Pod Update Only Permits update of:
	// - `spec.containers[*].image`
	// - `spec.initContainers[*].image`
	// - `spec.activeDeadlineSeconds`
	// - `spec.tolerations` (only additions to existing tolerations)
	// - `objectmeta.labels`
	// - `objectmeta.annotations`
	// compare the values of the pods to see if the values actually changed
	//
	// equality.Semantic is used here because providers may return empty but
	// non-nil maps and slices where the pod received from Kubernetes has nil
	// ones. Those are semantically the same, but comparing them with go-cmp
	// reports a difference and triggers a needless UpdatePod call.
	return equality.Semantic.DeepEqual(pod1.Spec.Containers, pod2.Spec.Containers) &&
		equality.Semantic.DeepEqual(pod1.Spec.InitContainers, pod2.Spec.InitContainers) &&
		equality.Semantic.DeepEqual(pod1.Spec.EphemeralContainers, pod2.Spec.EphemeralContainers) &&
		equality.Semantic.DeepEqual(pod1.Spec.ActiveDeadlineSeconds, pod2.Spec.ActiveDeadlineSeconds) &&
		equality.Semantic.DeepEqual(pod1.Spec.Tolerations, pod2.Spec.Tolerations) &&
		equality.Semantic.DeepEqual(pod1.Labels, pod2.Labels) &&
		equality.Semantic.DeepEqual(pod1.Annotations, pod2.Annotations)
}

func podsEqualWithResolvedEnvs(pod1, pod2 *corev1.Pod) bool {
	pod1 = pod1.DeepCopy()
	pod2 = pod2.DeepCopy()

	for i := range pod1.Spec.Containers {
		sortResolvedEnvVars(pod1.Spec.Containers[i].Env)
	}
	for i := range pod2.Spec.Containers {
		sortResolvedEnvVars(pod2.Spec.Containers[i].Env)
	}
	for i := range pod1.Spec.InitContainers {
		sortResolvedEnvVars(pod1.Spec.InitContainers[i].Env)
	}
	for i := range pod2.Spec.InitContainers {
		sortResolvedEnvVars(pod2.Spec.InitContainers[i].Env)
	}
	for i := range pod1.Spec.EphemeralContainers {
		sortResolvedEnvVars(pod1.Spec.EphemeralContainers[i].Env)
	}
	for i := range pod2.Spec.EphemeralContainers {
		sortResolvedEnvVars(pod2.Spec.EphemeralContainers[i].Env)
	}

	return podsEqual(pod1, pod2)
}

func sortResolvedEnvVars(envs []corev1.EnvVar) {
	sort.Slice(envs, func(i, j int) bool {
		if envs[i].Name != envs[j].Name {
			return envs[i].Name < envs[j].Name
		}
		return envs[i].Value < envs[j].Value
	})
}

func deleteGraceTimeEqual(old, new *int64) bool {
	if old == nil && new == nil {
		return true
	}
	if old != nil && new != nil {
		return *old == *new
	}
	return false
}

// podShouldEnqueue checks if two pods equal according to podsEqual func and DeleteTimeStamp
func podShouldEnqueue(oldPod, newPod *corev1.Pod) bool {
	if !podsEqual(oldPod, newPod) {
		return true
	}
	if !deleteGraceTimeEqual(oldPod.DeletionGracePeriodSeconds, newPod.DeletionGracePeriodSeconds) {
		return true
	}
	if !oldPod.DeletionTimestamp.Equal(newPod.DeletionTimestamp) {
		return true
	}
	return false
}

func (pc *PodController) handleProviderError(ctx context.Context, span trace.Span, origErr error, pod *corev1.Pod) {
	podPhase := corev1.PodPending
	if pod.Spec.RestartPolicy == corev1.RestartPolicyNever {
		podPhase = corev1.PodFailed
	}

	logger := log.G(ctx).WithFields(log.Fields{
		"podPhase": podPhase,
		"reason":   podStatusReasonProviderFailed,
	})

	var err error
	if pc.podStatusFieldManager != "" {
		// Applying removes what the field manager applied before and leaves out now, so start from the provider's
		// last report rather than drop its container statuses and conditions.
		var status corev1.PodStatus
		if last := pc.lastPodStatusFromProvider(pod); last != nil {
			status = *last
		}
		status.Phase = podPhase
		status.Reason = podStatusReasonProviderFailed
		status.Message = origErr.Error()
		err = pc.applyPodStatus(ctx, pod.Namespace, pod.Name, &status)
	} else {
		pod.ResourceVersion = "" // Blank out resource version to prevent object has been modified error
		pod.Status.Phase = podPhase
		pod.Status.Reason = podStatusReasonProviderFailed
		pod.Status.Message = origErr.Error()
		_, err = pc.client.Pods(pod.Namespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	}
	if err != nil {
		logger.WithError(err).Warn("Failed to write pod status")
	} else {
		logger.Info("Wrote pod status")
	}
	span.SetStatus(origErr)
}

func (pc *PodController) deletePod(ctx context.Context, pod *corev1.Pod) error {
	ctx, span := trace.StartSpan(ctx, "deletePod")
	defer span.End()
	ctx = addPodAttributes(ctx, span, pod)

	err := pc.provider.DeletePod(ctx, pod.DeepCopy())
	if err != nil {
		span.SetStatus(err)
		pc.recorder.Event(pod, corev1.EventTypeWarning, podEventDeleteFailed, err.Error())
		return err
	}
	pc.recorder.Event(pod, corev1.EventTypeNormal, podEventDeleteSuccess, "Delete pod in provider successfully")
	log.G(ctx).Debug("Deleted pod from provider")

	return nil
}

func shouldSkipPodStatusUpdate(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded ||
		pod.Status.Phase == corev1.PodFailed
}

func (pc *PodController) updatePodStatus(ctx context.Context, podFromKubernetes *corev1.Pod, key string) error {
	if shouldSkipPodStatusUpdate(podFromKubernetes) {
		return nil
	}

	ctx, span := trace.StartSpan(ctx, "updatePodStatus")
	defer span.End()
	ctx = addPodAttributes(ctx, span, podFromKubernetes)

	obj, ok := pc.knownPods.Load(key)
	if !ok {
		// This means there was a race and the pod has been deleted from K8s
		return nil
	}
	kPod := obj.(*knownPod)
	kPod.Lock()
	podFromProvider := kPod.lastPodStatusReceivedFromProvider.DeepCopy()
	kPod.Unlock()
	if podFromProvider == nil {
		// there is a small period of time between when we have a known pod initialized but it hasn't
		// been fully hydrated from the provider.
		return nil
	}
	// Pod deleted by provider due some reasons. e.g. a K8s provider, pod created by deployment would be evicted when node is not ready.
	// If we do not delete pod in K8s, deployment would not create a new one.
	if podFromProvider.DeletionTimestamp != nil && podFromKubernetes.DeletionTimestamp == nil {
		deleteOptions := metav1.DeleteOptions{
			GracePeriodSeconds: podFromProvider.DeletionGracePeriodSeconds,
		}
		current := metav1.NewTime(time.Now())
		if podFromProvider.DeletionTimestamp.Before(&current) {
			deleteOptions.GracePeriodSeconds = new(int64)
		}
		// check status here to avoid pod re-created deleted incorrectly. e.g. delete a pod from K8s and re-create it(statefulSet and so on),
		// pod in provider may not delete immediately. so deletionTimestamp is not nil. Then the re-created one would be deleted if we do not check pod status.
		if cmp.Equal(podFromKubernetes.Status, podFromProvider.Status) {
			if err := pc.client.Pods(podFromKubernetes.Namespace).Delete(ctx, podFromKubernetes.Name, deleteOptions); err != nil && !errors.IsNotFound(err) {
				span.SetStatus(err)
				return pkgerrors.Wrap(err, "error while delete pod in kubernetes")
			}
		}
	}

	var err error
	if pc.podStatusFieldManager != "" {
		err = pc.applyPodStatus(ctx, podFromKubernetes.Namespace, podFromKubernetes.Name, &podFromProvider.Status)
	} else {
		podToUpdate := podFromProvider
		if _, ok := pc.provider.(syncWrapper); ok {
			// A provider that implements only GetPodStatus reports a status and nothing else. The rest of podFromProvider
			// is the copy of the pod syncProviderWrapper took from the informer before asking for that status, which can be
			// older than podFromKubernetes. The pods/status subresource keeps the labels, annotations and finalizers of the
			// pod it is sent, so sending that copy would revert any change made to them since. Put the reported status on
			// the pod as the informer has it now instead.
			podToUpdate = podFromKubernetes.DeepCopy()
			podToUpdate.Status = podFromProvider.Status
		}

		// We need to do this because the other parts of the pod can be updated elsewhere. Since we're only updating
		// the pod status, and we should be the sole writers of the pod status, set the current ResourceVersion to
		// satisfy optimistic concurrency requirements.
		podToUpdate.ResourceVersion = podFromKubernetes.ResourceVersion
		_, err = pc.client.Pods(podFromKubernetes.Namespace).UpdateStatus(ctx, podToUpdate, metav1.UpdateOptions{})
	}
	if err != nil && !errors.IsNotFound(err) {
		span.SetStatus(err)
		return pkgerrors.Wrap(err, "error while writing pod status in kubernetes")
	}

	log.G(ctx).WithFields(log.Fields{
		"new phase":  string(podFromProvider.Status.Phase),
		"new reason": podFromProvider.Status.Reason,
		"old phase":  string(podFromKubernetes.Status.Phase),
		"old reason": podFromKubernetes.Status.Reason,
	}).Debug("Wrote pod status in kubernetes")

	return nil
}

// lastPodStatusFromProvider returns a copy of the status the provider last reported for pod, or nil if it has not
// reported one.
func (pc *PodController) lastPodStatusFromProvider(pod *corev1.Pod) *corev1.PodStatus {
	key := newPodUIDKey(pod).String()
	obj, ok := pc.knownPods.Load(key)
	if !ok {
		return nil
	}
	kPod := obj.(*knownPod)
	kPod.Lock()
	defer kPod.Unlock()
	if kPod.lastPodStatusReceivedFromProvider == nil {
		return nil
	}
	return kPod.lastPodStatusReceivedFromProvider.Status.DeepCopy()
}

// applyPodStatus writes status as the pod's status with server-side apply, under the configured field manager, so
// it leaves alone status that other field managers own.
func (pc *PodController) applyPodStatus(ctx context.Context, namespace, name string, status *corev1.PodStatus) error {
	// There is no generated conversion from a PodStatus to its apply configuration. A JSON round trip makes one that
	// holds only the fields status sets: encoding leaves out empty optional fields, and a zero metav1.Time, which
	// encodes as null, decodes to a nil pointer.
	b, err := json.Marshal(status)
	if err != nil {
		return pkgerrors.Wrap(err, "error while encoding pod status")
	}
	statusApply := &corev1apply.PodStatusApplyConfiguration{}
	if err := json.Unmarshal(b, statusApply); err != nil {
		return pkgerrors.Wrap(err, "error while decoding pod status")
	}
	_, err = pc.client.Pods(namespace).ApplyStatus(ctx, corev1apply.Pod(name, namespace).WithStatus(statusApply),
		metav1.ApplyOptions{FieldManager: pc.podStatusFieldManager, Force: true})
	return err
}

// enqueuePodStatusUpdate updates our pod status map, and marks the pod as dirty in the workqueue. The pod must be DeepCopy'd
// prior to enqueuePodStatusUpdate.
func (pc *PodController) enqueuePodStatusUpdate(ctx context.Context, pod *corev1.Pod) {
	ctx, cancel := context.WithTimeout(ctx, notificationRetryPeriod*queue.MaxRetries)
	defer cancel()

	ctx, span := trace.StartSpan(ctx, "enqueuePodStatusUpdate")
	defer span.End()
	ctx = span.WithField(ctx, "method", "enqueuePodStatusUpdate")

	// TODO (Sargun): Make this asynchronousish. Right now, if we are not cache synced, and we receive notifications
	// from the provider for pods that do not exist yet in our known pods map, we can get into an awkward situation.
	if _, err := cache.MetaNamespaceKeyFunc(pod); err != nil {
		log.G(ctx).WithError(err).Error("Error getting pod meta namespace key")
		span.SetStatus(err)
		return
	}
	key := newPodUIDKey(pod).String()
	ctx = span.WithField(ctx, "key", key)

	var obj any
	err := wait.PollUntilContextCancel(ctx, notificationRetryPeriod, true, func(ctx context.Context) (bool, error) {
		var ok bool
		obj, ok = pc.knownPods.Load(key)
		if ok {
			return true, nil
		}

		// Blind sync. Partial sync is better than nothing. If this returns false, the poll loop should not be invoked
		// again as it means the context has timed out.
		if !cache.WaitForNamedCacheSync("enqueuePodStatusUpdate", ctx.Done(), pc.podsInformer.Informer().HasSynced) {
			log.G(ctx).Warn("enqueuePodStatusUpdate proceeding with unsynced cache")
		}

		// The only transient error that pod lister returns is not found. The only case where not found
		// should happen, and the pod *actually* exists is the above -- where we haven't been able to finish sync
		// before context times out.
		// The other class of errors is non-transient
		_, err := pc.getPodByUID(ctx, pod.Namespace, pod.Name, pod.UID)
		if err != nil {
			return false, err
		}

		// err is nil, and therefore the pod exists in k8s, but does not exist in our known pods map. This likely means
		// that we're in some kind of startup synchronization issue where the provider knows about a pod (as it performs
		// recover, that we do not yet know about).
		return false, nil
	})

	if err != nil {
		if errdefs.IsNotFound(err) {
			err = fmt.Errorf("pod %q not found in pod lister: %w", key, err)
			log.G(ctx).WithError(err).Debug("not enqueuing pod status update")
		} else {
			log.G(ctx).WithError(err).Warn("not enqueuing pod status update due to error from pod lister")
		}
		span.SetStatus(err)
		return
	}

	kpod := obj.(*knownPod)
	kpod.Lock()
	if cmp.Equal(kpod.lastPodStatusReceivedFromProvider, pod) {
		kpod.lastPodStatusUpdateSkipped = true
		kpod.Unlock()
		return
	}
	kpod.lastPodStatusUpdateSkipped = false
	kpod.lastPodStatusReceivedFromProvider = pod
	kpod.Unlock()
	pc.syncPodStatusFromProvider.Enqueue(ctx, key)
}

func (pc *PodController) syncPodStatusFromProviderHandler(ctx context.Context, key string) (retErr error) {
	ctx, span := trace.StartSpan(ctx, "syncPodStatusFromProviderHandler")
	defer span.End()

	ctx = span.WithField(ctx, "key", key)
	log.G(ctx).Debug("processing pod status update")
	defer func() {
		span.SetStatus(retErr)
		if retErr != nil {
			log.G(ctx).WithError(retErr).Error("Error processing pod status update")
		}
	}()

	podKey, err := parsePodUIDKey(key)
	if err != nil {
		return pkgerrors.Wrap(err, "error splitting cache key")
	}

	pod, err := pc.getPodByUID(ctx, podKey.Namespace, podKey.Name, podKey.UID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			log.G(ctx).WithError(err).Debug("Skipping pod status update for pod missing in Kubernetes")
			return nil
		}
		return pkgerrors.Wrap(err, "error looking up pod")
	}

	return pc.updatePodStatus(ctx, pod, key)
}

func (pc *PodController) deletePodsFromKubernetesHandler(ctx context.Context, key string) (retErr error) {
	ctx, span := trace.StartSpan(ctx, "deletePodsFromKubernetesHandler")
	defer span.End()

	podKey, err := parsePodUIDKey(key)
	namespace, name, uid := podKey.Namespace, podKey.Name, podKey.UID
	ctx = span.WithFields(ctx, log.Fields{
		"namespace": namespace,
		"name":      name,
	})

	if err != nil {
		// Log the error as a warning, but do not requeue the key as it is invalid.
		log.G(ctx).Warn(pkgerrors.Wrapf(err, "invalid resource key: %q", key))
		span.SetStatus(err)
		return nil
	}

	defer func() {
		if retErr == nil {
			if w, ok := pc.provider.(syncWrapper); ok {
				w._deletePodKey(ctx, key)
			}
		}
	}()

	k8sPod, err := pc.podsLister.Pods(namespace).Get(name)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		span.SetStatus(err)
		return err
	}
	if k8sPod.UID != uid {
		if pc.legacyProvider {
			return nil
		}
		oldPod, err := pc.provider.GetPodByUID(ctx, namespace, name, uid)
		if errdefs.IsNotFound(err) {
			return nil
		}
		if err != nil {
			span.SetStatus(err)
			return err
		}
		if oldPod == nil {
			return nil
		}
		if oldPod.Namespace != namespace || oldPod.Name != name || oldPod.UID != uid {
			err = fmt.Errorf("provider returned a different pod for %q with UID %q", objectName(namespace, name), uid)
			span.SetStatus(err)
			return err
		}
		err = pc.provider.DeletePod(ctx, oldPod)
		if errdefs.IsNotFound(err) {
			return nil
		}
		if err != nil {
			span.SetStatus(err)
		}
		return err
	}
	if running(&k8sPod.Status) {
		log.G(ctx).Error("Force deleting pod in running state")
	}

	// We don't check with the provider before doing this delete. At this point, even if an outstanding pod status update
	// was in progress,
	deleteOptions := metav1.NewDeleteOptions(0)
	deleteOptions.Preconditions = metav1.NewUIDPreconditions(string(uid))
	err = pc.client.Pods(namespace).Delete(ctx, name, *deleteOptions)
	if errors.IsNotFound(err) {
		log.G(ctx).Warnf("Not deleting pod because %v", err)
		return nil
	}
	if errors.IsConflict(err) {
		log.G(ctx).Warnf("There was a conflict, maybe trying to delete a Pod that has been recreated: %v", err)
		return nil
	}
	if err != nil {
		span.SetStatus(err)
		return err
	}
	return nil
}
