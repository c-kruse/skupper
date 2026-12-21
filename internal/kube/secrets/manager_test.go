package secrets_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/skupperproject/skupper/internal/kube/secrets"
	"github.com/skupperproject/skupper/internal/qdr"
	corev1 "k8s.io/api/core/v1"
)

func TestTLSRevisionLifecycle(t *testing.T) {
	stored := fixtureTlsSecret("test-tls", "testing")
	stored.Annotations[tlsProfKey] = `[{"profileName":"test-tls","ordinal":10}]`
	cm := &corev1.ConfigMap{}
	config := &qdr.RouterConfig{
		SslProfiles: map[string]qdr.SslProfile{
			"test-tls": fixtureSslProfile("test-tls", "/unused", 10, 8, false),
		},
	}
	plan := func(publishConfig bool) map[string]qdr.SslProfile {
		t.Helper()
		before := stored.DeepCopy()
		history := secrets.ObserveTLSProfileRevisions([]*corev1.ConfigMap{cm}, []*qdr.RouterConfig{config})
		updated, next, active, err := secrets.PlanTLSProfiles(stored, config.SslProfiles, history, 2)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(stored, before) {
			t.Fatal("mutated Secret observation")
		}
		stored = updated
		if publishConfig {
			config.SslProfiles = next
			if err := secrets.WriteTLSProfileRevisions(cm, active); err != nil {
				t.Fatal(err)
			}
		}
		return next
	}

	// Upgrading from 2.2.x without a stored checksum bumps once, then stays flat across retries and restarts.
	got := plan(true)["test-tls"]
	if got.Ordinal != 11 || got.OldestValidOrdinal != 9 {
		t.Fatalf("legacy upgrade = %+v, want ordinal 11 / oldest 9", got)
	}
	got = plan(true)["test-tls"]
	if got.Ordinal != 11 || got.OldestValidOrdinal != 9 {
		t.Fatalf("settled restart = %+v, want ordinal 11 / oldest 9", got)
	}

	// Secret annotation keeps the {profileName, ordinal} schema.
	var secretEntries []map[string]any
	if err := json.Unmarshal([]byte(stored.Annotations[tlsProfKey]), &secretEntries); err != nil {
		t.Fatal(err)
	}
	if len(secretEntries) != 1 || len(secretEntries[0]) != 2 {
		t.Fatalf("unexpected Secret annotation shape: %s", stored.Annotations[tlsProfKey])
	}

	// Rotate bytes and interrupt ConfigMap publication repeatedly: Secret advances once and stays put.
	stored.Data["tls.crt"] = []byte("rotated certificate")
	staged := plan(false)["test-tls"]
	if staged.Ordinal != 12 || staged.OldestValidOrdinal != 10 {
		t.Fatalf("staged rotation = %+v, want ordinal 12 / oldest 10", staged)
	}
	retry := plan(false)["test-tls"]
	if retry.Ordinal != 12 || retry.OldestValidOrdinal != 10 {
		t.Fatalf("retry after failed ConfigMap write inflated ordinal: %+v", retry)
	}
	got = plan(true)["test-tls"]
	if got.Ordinal != 12 || got.OldestValidOrdinal != 10 {
		t.Fatalf("completed rotation = %+v, want ordinal 12 / oldest 10", got)
	}

	// Withdraw profile from skrouterd.json while still declared (Secret deleted), then recreate Secret with new bytes.
	history := secrets.ObserveTLSProfileRevisions([]*corev1.ConfigMap{cm}, []*qdr.RouterConfig{config})
	config.SslProfiles = map[string]qdr.SslProfile{}
	if err := secrets.WriteTLSProfileRevisions(cm, map[string]secrets.TLSProfileRevision{"test-tls": history["test-tls"]}); err != nil {
		t.Fatal(err)
	}
	recreated := fixtureTlsSecret("test-tls", "testing")
	recreated.Data["tls.crt"] = []byte("recreated certificate")
	stored = recreated
	config.SslProfiles["test-tls"] = fixtureSslProfile("test-tls", "/unused", 0, 0, false)
	got = plan(true)["test-tls"]
	if got.Ordinal != 13 || got.OldestValidOrdinal != 11 {
		t.Fatalf("recreated Secret reset ordinal: %+v, want ordinal 13 / oldest 11", got)
	}

	// Stripping the Secret annotation without changing bytes restores ordinal without inflating.
	delete(stored.Annotations, tlsProfKey)
	got = plan(true)["test-tls"]
	if got.Ordinal != 13 || got.OldestValidOrdinal != 11 {
		t.Fatalf("stripped Secret annotation inflated ordinal: %+v, want ordinal 13 / oldest 11", got)
	}

	// A newer observed skrouterd.json ordinal advances past the unknown content boundary.
	profile := config.SslProfiles["test-tls"]
	profile.Ordinal, profile.OldestValidOrdinal = 15, 14
	config.SslProfiles["test-tls"] = profile
	got = plan(true)["test-tls"]
	if got.Ordinal != 16 || got.OldestValidOrdinal != 14 {
		t.Fatalf("newer observed config = %+v, want ordinal 16 / oldest 14", got)
	}

	// Undeclared profiles are pruned immediately once no longer active.
	if err := secrets.WriteTLSProfileRevisions(cm, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := cm.Annotations[secrets.AnnotationKeyTlsProfileRevisions]; ok {
		t.Fatalf("expected annotation removed when no profiles remain: %s", cm.Annotations[secrets.AnnotationKeyTlsProfileRevisions])
	}
}
