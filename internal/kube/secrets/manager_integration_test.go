//go:build integration

package secrets_test

import (
	"context"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/skupperproject/skupper/internal/kube/secrets"
	"github.com/skupperproject/skupper/internal/qdr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

type tlsWriteCounter struct {
	next   http.RoundTripper
	writes *atomic.Int64
}

func (c tlsWriteCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == "POST" || req.Method == "PUT" || req.Method == "PATCH" || req.Method == "DELETE" {
		c.writes.Add(1)
	}
	return c.next.RoundTrip(req)
}

func TestRealAPITLSRevisionRecovery(t *testing.T) {
	env := &envtest.Environment{UseExistingCluster: ptr.To(false)}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	var writes atomic.Int64
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper { return tlsWriteCounter{next, &writes} }
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "testing"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	api := client.CoreV1().Secrets("testing")
	initial := fixtureOpaqueTlsSecret("test-tls", "testing")
	initial.Annotations[tlsProfKey] = `[{"profileName":"test-tls","ordinal":8},{"profileName":"test-tls-profile","ordinal":5}]`
	initial, err = api.Create(ctx, initial, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	profiles := map[string]qdr.SslProfile{
		"test-tls":         fixtureSslProfile("test-tls", "/unused", 7, 6, false),
		"test-tls-profile": fixtureSslProfile("test-tls-profile", "/unused", 4, 3, true),
	}
	read := func() *corev1.Secret {
		t.Helper()
		current, err := api.Get(ctx, initial.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	persist := func(observed *corev1.Secret) (map[string]qdr.SslProfile, error) {
		updated, next, err := secrets.PlanTLSProfiles(observed, profiles, 2)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(updated, observed) {
			if _, err := api.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
				return nil, err
			}
		}
		return next, nil
	}
	// Persist both content associations, then crash before config publication.
	if _, err := persist(read()); err != nil {
		t.Fatal(err)
	}
	if profiles["test-tls"].Ordinal != 7 {
		t.Fatal("planning changed published configuration")
	}
	profiles, err = persist(read())
	if err != nil {
		t.Fatal(err)
	}
	if profiles["test-tls"].Ordinal != 9 || profiles["test-tls-profile"].Ordinal != 6 {
		t.Fatalf("recovery: %+v", profiles)
	}
	stale := initial.DeepCopy()
	stale.Data["tls.crt"] = []byte("stale content")
	if _, err := persist(stale); !apierrors.IsConflict(err) {
		t.Fatalf("stale revision must conflict: %v", err)
	}
	rotated := read()
	rotated.Data["tls.crt"] = []byte("new certificate")
	if _, err := api.Update(ctx, rotated, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := persist(read()); err != nil {
		t.Fatal(err)
	}
	profiles, err = persist(read())
	if err != nil {
		t.Fatal(err)
	}
	if profiles["test-tls"].Ordinal != 10 || profiles["test-tls-profile"].Ordinal != 7 {
		t.Fatalf("rotation recovery: %+v", profiles)
	}
	before := writes.Load()
	for range 5 {
		observed := read()
		copy := observed.DeepCopy()
		profiles, err = persist(observed)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(observed, copy) {
			t.Fatal("mutated observation")
		}
	}
	if n := writes.Load() - before; n != 0 {
		t.Fatalf("settled restart writes=%d", n)
	}
}
