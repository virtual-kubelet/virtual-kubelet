package nodeutil

import (
	"context"
	"testing"

	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
)

// listers serves objs the way the informers the PodController reads from do.
func listers(t *testing.T, objs ...any) (corev1listers.SecretLister, corev1listers.ConfigMapLister, corev1listers.ServiceLister) {
	t.Helper()
	newIndexer := func() cache.Indexer {
		return cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	}
	secrets, configMaps, services := newIndexer(), newIndexer(), newIndexer()
	for _, obj := range objs {
		var indexer cache.Indexer
		switch obj.(type) {
		case *v1.Secret:
			indexer = secrets
		case *v1.ConfigMap:
			indexer = configMaps
		case *v1.Service:
			indexer = services
		default:
			t.Fatalf("unsupported object %T", obj)
		}
		assert.NilError(t, indexer.Add(obj))
	}
	return corev1listers.NewSecretLister(secrets), corev1listers.NewConfigMapLister(configMaps), corev1listers.NewServiceLister(services)
}

func TestPopulateEnvironmentVariables(t *testing.T) {
	const ns = "ns"
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "secret"},
		Data:       map[string][]byte{"TOKEN": []byte("s3cr3t")},
	}
	configMap := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "config"},
		Data:       map[string]string{"MODE": "fast"},
	}
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "db"},
		Spec:       v1.ServiceSpec{ClusterIP: "10.0.0.1", Ports: []v1.ServicePort{{Protocol: v1.ProtocolTCP, Port: 5432}}},
	}
	secrets, configMaps, services := listers(t, secret, configMap, service)

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pod"},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name:    "main",
			EnvFrom: []v1.EnvFromSource{{ConfigMapRef: &v1.ConfigMapEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: "config"}}}},
			Env: []v1.EnvVar{
				{Name: "TOKEN", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: "secret"}, Key: "TOKEN",
				}}},
				{Name: "POD_NAME", ValueFrom: &v1.EnvVarSource{FieldRef: &v1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"}}},
				{Name: "GREETING", Value: "$(POD_NAME)-$(MODE)"},
			},
		}}},
	}

	err := PopulateEnvironmentVariables(context.Background(), pod, secrets, configMaps, services, record.NewFakeRecorder(10))
	assert.NilError(t, err)

	c := pod.Spec.Containers[0]
	assert.Check(t, is.Len(c.EnvFrom, 0))
	env := map[string]string{}
	for _, e := range c.Env {
		assert.Check(t, e.ValueFrom == nil, "%s still refers to its source", e.Name)
		env[e.Name] = e.Value
	}
	assert.Check(t, is.Equal(env["MODE"], "fast"))
	assert.Check(t, is.Equal(env["TOKEN"], "s3cr3t"))
	assert.Check(t, is.Equal(env["POD_NAME"], "pod"))
	assert.Check(t, is.Equal(env["GREETING"], "pod-fast"))
	assert.Check(t, is.Equal(env["DB_SERVICE_HOST"], "10.0.0.1"))
}

func TestPopulateEnvironmentVariablesMissingMandatoryReference(t *testing.T) {
	secrets, configMaps, services := listers(t)
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pod"},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name: "main",
			Env: []v1.EnvVar{{Name: "TOKEN", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: "absent"}, Key: "TOKEN",
			}}}},
		}}},
	}

	err := PopulateEnvironmentVariables(context.Background(), pod, secrets, configMaps, services, record.NewFakeRecorder(10))
	assert.Check(t, is.ErrorContains(err, `secret "absent" not found`))
}
