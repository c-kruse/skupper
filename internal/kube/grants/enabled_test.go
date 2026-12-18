package grants

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/skupperproject/skupper/internal/kube/client/fake"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
)

func TestGrantServerCredentials(t *testing.T) {
	local, err := tf.secret("creds", "controller", "initial", nil)
	assert.NilError(t, err)
	rotated, err := tf.secret("creds", "controller", "rotated", nil)
	assert.NilError(t, err)
	foreign := rotated.DeepCopy()
	foreign.Namespace = "site"
	for _, tt := range []struct {
		name, watchNamespace string
		secret               *corev1.Secret
	}{
		{"all namespaces", metav1.NamespaceAll, local},
		{"watch outside controller namespace", "site", local},
		{"same name in controlled namespace", metav1.NamespaceAll, foreign},
	} {
		t.Run(tt.name, func(t *testing.T) {
			grant := tf.grant("ignored", "controller", "")
			client, err := fake.NewFakeClient("controller", []runtime.Object{tt.secret}, []runtime.Object{grant}, "")
			assert.NilError(t, err)
			processor := watchers.NewEventProcessor("Controller", client)
			secrets := processor.WatchAllSecrets(tt.watchNamespace, nil)
			controlled := func(namespace string) bool { return namespace == "site" }
			gc := enabled(processor, "controller", tt.watchNamespace, &GrantConfig{TlsCredentialsSecret: "creds"}, nil, controlled, secrets)
			stop := make(chan struct{})
			defer close(stop)
			processor.StartWatchers(stop)
			assert.Assert(t, processor.WaitForCacheSync(stop))
			gc.recoverGrants()
			gc.recoverSecrets()
			assert.Assert(t, gc.grants.get(string(grant.UID)) == nil)
			if tt.secret == foreign {
				assert.Equal(t, gc.grants.getCA(), "")
				processor.TestProcessAll()
				assert.Equal(t, gc.grants.getCA(), "")
				return
			}
			assert.Equal(t, gc.grants.getCA(), string(local.Data["ca.crt"]))
			processor.TestProcessAll()
			assert.Assert(t, gc.grants.get(string(grant.UID)) == nil)
			_, err = client.GetKubeClient().CoreV1().Secrets("controller").Update(t.Context(), rotated, metav1.UpdateOptions{})
			assert.NilError(t, err)
			err = wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
				processor.TestProcessAll()
				return gc.grants.getCA() == string(rotated.Data["ca.crt"]), nil
			})
			assert.NilError(t, err)
		})
	}
}

func Test_tlsCredentialsUpdated(t *testing.T) {
	secret, err := tf.secret("simple", "test", "My Subject", []string{"foo.com", "bar.org"})
	if err != nil {
		t.Error(err)
	}

	var tests = []struct {
		name   string
		key    string
		secret *corev1.Secret
	}{
		{
			name:   "simple",
			key:    "test/simple",
			secret: secret,
		},
		{
			name:   "non tls secret",
			key:    "test/simple",
			secret: tf.genericSecret("simple", "test"),
		},
		{
			name: "nil secret",
			key:  "test/simple",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gc := &GrantsEnabled{
				grants: newGrants(nil, nil, "https", ""),
				logger: slog.Default(),
			}
			gc.server = newServer(":0", true, gc.grants)
			err := gc.tlsCredentialsUpdated(tt.key, tt.secret)
			if err != nil {
				t.Error(err)
			}
		})
	}
}
