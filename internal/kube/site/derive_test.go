package site_test

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	skuppertypes "github.com/skupperproject/skupper/api/types"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/site"
	"github.com/skupperproject/skupper/internal/kube/site/labels"
	"github.com/skupperproject/skupper/internal/qdr"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func derivedConfigMap(t *testing.T, definition *skupperv2alpha1.Site, name string, config *qdr.RouterConfig) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: definition.Namespace, Name: name,
		Labels:          map[string]string{"internal.skupper.io/router-config": ""},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: definition.Name, UID: definition.UID}},
	}}
	assert.NilError(t, (kubeqdr.ConfigMapWriter{CompressionThreshold: 1}).WriteConfigMap(config, cm))
	return cm
}

func TestDeriveRoutingRejectedAccessReservesPorts(t *testing.T) {
	definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}, Spec: skupperv2alpha1.SiteSpec{Edge: true}}
	s := site.Snapshot{
		Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true},
		Sites: []*skupperv2alpha1.Site{definition},
		RouterAccesses: []*skupperv2alpha1.RouterAccess{{ObjectMeta: metav1.ObjectMeta{Name: "access"}, Spec: skupperv2alpha1.RouterAccessSpec{
			Roles: []skupperv2alpha1.RouterAccessRole{{Name: "inter-router", Port: 1024}, {Name: "edge", Port: 1026}},
		}}},
		Listeners: []*skupperv2alpha1.Listener{
			{ObjectMeta: metav1.ObjectMeta{Name: "first"}, Spec: skupperv2alpha1.ListenerSpec{Host: "first", Port: 8080}},
			{ObjectMeta: metav1.ObjectMeta{Name: "second"}, Spec: skupperv2alpha1.ListenerSpec{Host: "second", Port: 8080}},
		},
	}
	edge, err := site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.Assert(t, edge.RouterAccessErrors["access"] != nil)
	config := edge.Configs["skupper-router"]
	assert.Equal(t, len(config.Bridges.TcpListeners), 2)
	for _, listener := range config.Bridges.TcpListeners {
		assert.Assert(t, listener.Port != "1024" && listener.Port != "1026", "rejected access still needs its declared ports after a mode change")
	}
	s.ConfigMaps = map[string]*corev1.ConfigMap{"skupper-router": derivedConfigMap(t, definition, "skupper-router", config)}
	definition.Spec.Edge = false
	interior, err := site.DeriveRouting(s)
	assert.NilError(t, err)
	for name, listener := range config.Bridges.TcpListeners {
		assert.Equal(t, interior.Configs["skupper-router"].Bridges.TcpListeners[name].Port, listener.Port)
	}
	assert.Equal(t, interior.Configs["skupper-router"].Listeners["access-inter-router"].Port, int32(1024))
	assert.Equal(t, interior.Configs["skupper-router"].Listeners["access-edge"].Port, int32(1026))
}

func TestDeriveRoutingLeavesHostHealthToAdaptor(t *testing.T) {
	desired, err := site.Derive(site.Snapshot{
		Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true},
		Sites: []*skupperv2alpha1.Site{{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}}},
		Connectors: []*skupperv2alpha1.Connector{{ObjectMeta: metav1.ObjectMeta{Name: "backend"}, Spec: skupperv2alpha1.ConnectorSpec{
			Host: "unreachable.example", Port: 8080, RoutingKey: "backend", Settings: map[string]string{"enable-health-check": "true"},
		}}},
	})
	assert.NilError(t, err)
	assert.NilError(t, desired.Connectors["backend"].Err)
	connector := desired.Configs["skupper-router"].Bridges.TcpConnectors["connector/backend@unreachable.example"]
	assert.Equal(t, connector.Host, "unreachable.example")
	assert.Equal(t, connector.Port, "8080")
	for _, object := range desired.Native {
		if object.GetKind() != "Role" {
			continue
		}
		var role rbacv1.Role
		assert.NilError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &role))
		assert.Assert(t, slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
			return slices.Contains(rule.APIGroups, "skupper.io") && slices.Contains(rule.Resources, "connectors") &&
				slices.Contains(rule.Verbs, "get") && slices.Contains(rule.Verbs, "list") && slices.Contains(rule.Verbs, "watch")
		}))
		return
	}
	t.Fatal("router Role was not authored")
}

func TestDeriveRoutingDurableRecovery(t *testing.T) {
	definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "active", Namespace: "target", UID: "site-uid"}, Spec: skupperv2alpha1.SiteSpec{HA: true}}
	definition.Status.Network = []skupperv2alpha1.SiteRecord{{Services: []skupperv2alpha1.ServiceRecord{{RoutingKey: "per-target.zebra", Connectors: []string{"remote"}}}}}
	primary := qdr.InitialConfig("existing-router", "site-uid", "old", false, 3)
	primary.Bridges.TcpListeners["listener/regular"] = qdr.TcpEndpoint{Name: "listener/regular", Address: "regular-key", Port: "2401"}
	primary.Bridges.TcpListeners["multiAddress/priority"] = qdr.TcpEndpoint{Name: "multiAddress/priority", Port: "2402"}
	primary.Bridges.TcpListeners["listener/named@zebra"] = qdr.TcpEndpoint{Name: "listener/named@zebra", Address: "per-target.zebra", Port: "2403"}
	primary.SslProfiles["link-credentials-profile"] = qdr.SslProfile{Name: "link-credentials-profile", Ordinal: 7, OldestValidOrdinal: 6}
	secondary := qdr.InitialConfig("existing-secondary", "site-uid", "old", false, 3)
	secondary.Bridges.TcpListeners["listener/regular"] = qdr.TcpEndpoint{Name: "listener/regular", Address: "regular-key", Port: "2411"}
	credential := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "link-credentials", Namespace: "target", Annotations: map[string]string{
		"internal.skupper.io/tls-profile-context": `[{"profileName":"link-credentials-profile","ordinal":8}]`,
	}}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"ca.crt": []byte("public-ca")}}
	s := site.Snapshot{
		Namespace: "target", SnapshotParameters: site.SnapshotParameters{Controlled: true, Version: "test"},
		Sites: []*skupperv2alpha1.Site{definition},
		ConfigMaps: map[string]*corev1.ConfigMap{
			"skupper-router":   derivedConfigMap(t, definition, "skupper-router", &primary),
			"skupper-router-2": derivedConfigMap(t, definition, "skupper-router-2", &secondary),
		},
		Secrets: map[string]*corev1.Secret{"link-credentials": credential},
		Listeners: []*skupperv2alpha1.Listener{
			{ObjectMeta: metav1.ObjectMeta{Name: "named", Namespace: "target"}, Spec: skupperv2alpha1.ListenerSpec{Host: "unused", Port: 81, RoutingKey: "per-target", ExposePodsByName: true}},
			{ObjectMeta: metav1.ObjectMeta{Name: "regular", Namespace: "target"}, Spec: skupperv2alpha1.ListenerSpec{Host: "service", Port: 80, RoutingKey: "regular-key"}},
		},
		MultiKeyListeners: []*skupperv2alpha1.MultiKeyListener{{ObjectMeta: metav1.ObjectMeta{Name: "priority", Namespace: "target"}, Spec: skupperv2alpha1.MultiKeyListenerSpec{
			Host: "priority-service", Port: 82, Strategy: skupperv2alpha1.MultiKeyListenerStrategy{Priority: &skupperv2alpha1.PriorityStrategySpec{RoutingKeys: []string{"first", "second"}}},
		}}},
		RouterAccesses: []*skupperv2alpha1.RouterAccess{{ObjectMeta: metav1.ObjectMeta{Name: "access", Namespace: "target"}, Spec: skupperv2alpha1.RouterAccessSpec{Roles: []skupperv2alpha1.RouterAccessRole{{Name: "inter-router", Port: 55671}}}}},
		Links: []*skupperv2alpha1.Link{{ObjectMeta: metav1.ObjectMeta{Name: "upstream", Namespace: "target"}, Spec: skupperv2alpha1.LinkSpec{
			TlsCredentials: "link-credentials", Endpoints: []skupperv2alpha1.Endpoint{{Name: "inter-router", Host: "remote.example", Port: "55671"}},
		}}},
	}
	oldSite, oldSecret, oldConfig := definition.DeepCopy(), credential.DeepCopy(), s.ConfigMaps["skupper-router"].DeepCopy()
	d, err := site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.DeepEqual(t, d.Groups, []string{"skupper-router", "skupper-router-2"})
	for _, group := range d.Groups {
		config := d.Configs[group]
		assert.Equal(t, config.Bridges.TcpListeners["listener/regular"].Port, "2401")
		assert.Equal(t, config.Bridges.TcpListeners["listener/named"].Address, "per-target")
		assert.Equal(t, config.Bridges.TcpListeners["multiAddress/priority"].Port, "2402")
		assert.Equal(t, config.Bridges.TcpListeners["listener/named@zebra"].Port, "2403")
		assert.Equal(t, config.Bridges.ListenerAddresses["priority/first"].Value, 1)
		assert.Equal(t, config.Bridges.ListenerAddresses["priority/second"].Value, 0)
		assert.Equal(t, config.Connectors["upstream"].Host, "remote.example")
		assert.Equal(t, config.SslProfiles["link-credentials-profile"].Ordinal, uint64(9))
	}
	_, primaryMesh := d.Configs["skupper-router"].Connectors["skupper-router"]
	assert.Assert(t, !primaryMesh)
	assert.Equal(t, d.Configs["skupper-router-2"].Connectors["skupper-router"].Host, "skupper-router")
	assert.Equal(t, d.Exposures["zebra"].Ports["named"].TargetPort, 2403)
	assert.Equal(t, d.Exposures["unused"].Ports["named"].Port, 81, "per-target exposure retains the ordinary Service")
	assert.DeepEqual(t, definition, oldSite)
	assert.DeepEqual(t, credential, oldSecret)
	assert.DeepEqual(t, s.ConfigMaps["skupper-router"], oldConfig)
	// Model interruption after Secret persistence but before either group write.
	// A new derivation has no prior worker state and must recover the same9.
	s.Secrets = d.TLSSecrets
	restarted, err := site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.Equal(t, restarted.Configs["skupper-router"].SslProfiles["link-credentials-profile"].Ordinal, uint64(9))
	for _, group := range d.Groups {
		s.ConfigMaps[group] = derivedConfigMap(t, definition, group, restarted.Configs[group])
	}
	settled, err := site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.DeepEqual(t, settled.Configs, restarted.Configs)
	assert.DeepEqual(t, settled.TLSSecrets, restarted.TLSSecrets)
	// Durable network status matching Site.Status still rebuilds per-target state.
	// Withdrawing that durable observation removes bridge and exposure together.
	definition.Status.Network = nil
	withdrawn, err := site.DeriveRouting(s)
	assert.NilError(t, err)
	_, exists := withdrawn.Exposures["zebra"]
	assert.Assert(t, !exists)
	_, exists = withdrawn.Configs["skupper-router"].Bridges.TcpListeners["listener/named@zebra"]
	assert.Assert(t, !exists)
	assert.Equal(t, withdrawn.Configs["skupper-router"].Bridges.TcpListeners["listener/named"].Address, "per-target")
}

func TestDeriveRoutingPodAndSourceEligibility(t *testing.T) {
	ready := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ready", Namespace: "source", UID: "ready-uid", Labels: map[string]string{"app": "backend"}}, Status: corev1.PodStatus{
		Phase: corev1.PodRunning, PodIP: "10.2.0.7", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
	}}
	unready := ready.DeepCopy()
	unready.Name, unready.UID, unready.Status.PodIP = "unready", "unready-uid", "10.2.0.8"
	unready.Status.Conditions = nil
	deleted := ready.DeepCopy()
	deleted.Name, deleted.UID = "deleted", "deleted-uid"
	timestamp := metav1.NewTime(time.Unix(10, 0))
	deleted.DeletionTimestamp = &timestamp
	pending := ready.DeepCopy()
	pending.Name, pending.UID, pending.Status.Phase = "pending", "pending-uid", corev1.PodPending
	s := site.Snapshot{
		Namespace: "target", SnapshotParameters: site.SnapshotParameters{Controlled: true, SourcesControlled: map[string]bool{"source": true}},
		Sites:    []*skupperv2alpha1.Site{{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "target", UID: "site-uid"}}},
		Pods:     map[site.PodSubscription][]*corev1.Pod{{Namespace: "source", Selector: "app=backend"}: {unready, pending, deleted, ready}},
		Attached: []*skupperv2alpha1.AttachedConnector{{ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "source", UID: "attached-uid"}, Spec: skupperv2alpha1.AttachedConnectorSpec{SiteNamespace: "target", Selector: "app=backend", Port: 8080}}},
		Bindings: []*skupperv2alpha1.AttachedConnectorBinding{{ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "target"}, Spec: skupperv2alpha1.AttachedConnectorBindingSpec{ConnectorNamespace: "source", RoutingKey: "route", ExposePodsByName: true}}},
	}
	d, err := site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.Equal(t, len(d.Configs["skupper-router"].Bridges.TcpConnectors), 2)
	assert.DeepEqual(t, d.Attached["source/remote"].SelectedPods, []skupperv2alpha1.PodDetails{{Name: "ready", UID: "ready-uid", IP: "10.2.0.7"}})
	s.Attached[0].Spec.IncludeNotReadyPods = true
	d, err = site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.Equal(t, len(d.Configs["skupper-router"].Bridges.TcpConnectors), 4)
	// Current policy, not a captured watcher closure, controls membership.
	s.Attached[0].Spec.Selector = "app=other"
	d, err = site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.Equal(t, len(d.Configs["skupper-router"].Bridges.TcpConnectors), 0)
	assert.Assert(t, d.Bindings["remote"].Err != nil)
	s.Attached[0].Spec.Selector = "app=backend"
	s.SourcesControlled["source"] = false
	d, err = site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.Equal(t, len(d.Configs["skupper-router"].Bridges.TcpConnectors), 0)
	assert.Equal(t, len(d.Attached), 0, "lost source namespace must not receive status writes")
	assert.Assert(t, d.Bindings["remote"].Err != nil)
	s.SourcesControlled["source"] = true
	s.Attached[0].Spec.SiteNamespace = "new-target"
	d, err = site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.Equal(t, len(d.Configs["skupper-router"].Bridges.TcpConnectors), 0)
	assert.Equal(t, len(d.Attached), 0, "former target must not author definition status")
}

func TestActiveSiteDurableOwnership(t *testing.T) {
	a := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "target", UID: "a-uid"}}
	b := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "target", UID: "b-uid"}}
	s := site.Snapshot{Namespace: "target", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{b, a}}
	active, err := s.ActiveSite()
	assert.NilError(t, err)
	assert.Equal(t, active.Name, "a")
	config := qdr.InitialConfig("existing", "b-uid", "old", false, 3)
	s.ConfigMaps = map[string]*corev1.ConfigMap{"skupper-router-2": derivedConfigMap(t, b, "skupper-router-2", &config)}
	active, err = s.ActiveSite()
	assert.NilError(t, err)
	assert.Equal(t, active.Name, "b", "secondary surviving config preserves active identity")
	b.UID = "replacement-uid"
	_, err = s.ActiveSite()
	assert.Assert(t, err != nil, "same-name replacement must not steal old infrastructure")
	s.Controlled = false
	active, err = s.ActiveSite()
	assert.NilError(t, err)
	assert.Assert(t, active == nil)
	s.Controlled = true
	s.ConfigMaps = nil
	s.Services = map[string]*corev1.Service{"shared": {ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "target"}}}
	s.Listeners = []*skupperv2alpha1.Listener{{ObjectMeta: metav1.ObjectMeta{Name: "listener", Namespace: "target"}, Spec: skupperv2alpha1.ListenerSpec{Host: "shared", Port: 80, RoutingKey: "route"}}}
	d, err := site.DeriveRouting(s)
	assert.NilError(t, err)
	assert.Assert(t, d.Listeners["listener"].Err != nil)
	assert.Equal(t, len(d.Exposures), 0)
	assert.Assert(t, reflect.DeepEqual(s.Services["shared"].OwnerReferences, []metav1.OwnerReference(nil)))
	for _, resource := range []string{"deployments", "serviceaccounts", "roles", "rolebindings"} {
		t.Run("native-only "+resource, func(t *testing.T) {
			gvr := schema.GroupVersionResource{Resource: resource}
			names := []string{"skupper-router"}
			if resource == "deployments" {
				names = append(names, "skupper-router-2")
			}
			for _, name := range names {
				anchor := &unstructured.Unstructured{}
				anchor.SetName(name)
				anchor.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: b.Name, UID: b.UID}})
				incidental := anchor.DeepCopy()
				incidental.SetName("custom")
				incidental.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: a.Name, UID: a.UID}})
				snapshot := site.Snapshot{SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{a, b},
					Native: map[schema.GroupVersionResource]map[string]*unstructured.Unstructured{gvr: {name: anchor, "custom": incidental}}}
				chosen, err := snapshot.ActiveSite()
				assert.NilError(t, err)
				assert.Equal(t, chosen.Name, b.Name, "only actual named infrastructure anchors identity")
				anchor.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: b.Name, UID: "old-uid"}})
				_, err = snapshot.ActiveSite()
				assert.Assert(t, err != nil, "native-only old UID prevents replacement adoption")
				anchor.SetOwnerReferences(nil)
				chosen, err = snapshot.ActiveSite()
				assert.NilError(t, err)
				assert.Equal(t, chosen.Name, a.Name, "foreign ownership is not an identity anchor")
			}
		})
	}
}

func TestDeriveListenerIncumbency(t *testing.T) {
	for _, perTarget := range []bool{false, true} {
		t.Run(map[bool]string{false: "routing key edit", true: "per target"}[perTarget], func(t *testing.T) {
			definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}}
			incumbent := &skupperv2alpha1.Listener{ObjectMeta: metav1.ObjectMeta{Name: "z-incumbent", Namespace: "test"}, Spec: skupperv2alpha1.ListenerSpec{Host: "shared", Port: 80, RoutingKey: "new-route", ExposePodsByName: perTarget}}
			competitor := &skupperv2alpha1.Listener{ObjectMeta: metav1.ObjectMeta{Name: "a-rejected", Namespace: "test"}, Spec: skupperv2alpha1.ListenerSpec{Host: "shared", Port: 80, RoutingKey: "competitor"}}
			config := qdr.InitialConfig("existing", "site-uid", "old", false, 3)
			name := "listener/z-incumbent"
			if perTarget {
				name += "@pod"
			}
			config.Bridges.TcpListeners[name] = qdr.TcpEndpoint{Name: name, Address: "old-route", Port: "2457"}
			s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{definition}, Listeners: []*skupperv2alpha1.Listener{competitor, incumbent}, ConfigMaps: map[string]*corev1.ConfigMap{"skupper-router": derivedConfigMap(t, definition, "skupper-router", &config)}}
			d, err := site.DeriveRouting(s)
			assert.NilError(t, err)
			assert.NilError(t, d.Listeners[incumbent.Name].Err)
			assert.Assert(t, d.Listeners[competitor.Name].Err != nil)
		})
	}
}

func TestDeriveServicePortIncumbency(t *testing.T) {
	for _, incumbentKind := range []string{"Listener", "MultiKeyListener"} {
		for _, contenderKind := range []string{"Listener", "MultiKeyListener"} {
			t.Run(incumbentKind+" against "+contenderKind, func(t *testing.T) {
				definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}}
				s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{definition}}
				add := func(kind, name string) {
					if kind == "Listener" {
						s.Listeners = append(s.Listeners, &skupperv2alpha1.Listener{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test"}, Spec: skupperv2alpha1.ListenerSpec{Host: "shared", Port: 8080, RoutingKey: name}})
					} else {
						s.MultiKeyListeners = append(s.MultiKeyListeners, &skupperv2alpha1.MultiKeyListener{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test"}, Spec: skupperv2alpha1.MultiKeyListenerSpec{Host: "shared", Port: 8080, Strategy: skupperv2alpha1.MultiKeyListenerStrategy{Priority: &skupperv2alpha1.PriorityStrategySpec{RoutingKeys: []string{name}}}}})
					}
				}
				add(incumbentKind, "z-incumbent")
				first, err := site.DeriveRouting(s)
				assert.NilError(t, err)
				portName := "z-incumbent"
				if incumbentKind == "MultiKeyListener" {
					portName = "multiaddress-" + portName
				}
				published := first.Exposures["shared"].Ports[portName]
				s.Services = map[string]*corev1.Service{"shared": {
					ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "test", OwnerReferences: []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: definition.Name, UID: definition.UID}}},
					Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: published.Name, Port: int32(published.Port), Protocol: corev1.ProtocolTCP}}},
				}}
				s.ConfigMaps = map[string]*corev1.ConfigMap{"skupper-router": derivedConfigMap(t, definition, "skupper-router", first.Configs["skupper-router"])}
				add(contenderKind, "a-contender")
				check := func(winner string) site.RoutingDesired {
					t.Helper()
					d, err := site.DeriveRouting(s)
					assert.NilError(t, err)
					for _, listener := range s.Listeners {
						assert.Equal(t, d.Listeners[listener.Name].Err == nil, listener.Name == winner)
					}
					for _, listener := range s.MultiKeyListeners {
						assert.Equal(t, d.MultiKeyListeners[listener.Name].Err == nil, listener.Name == winner)
					}
					assert.Equal(t, len(d.Exposures["shared"].Ports), 1)
					assert.Equal(t, len(d.Configs["skupper-router"].Bridges.TcpListeners), 1)
					kind := incumbentKind
					if winner == "a-contender" {
						kind = contenderKind
					}
					endpoint := "listener/" + winner
					if kind == "MultiKeyListener" {
						endpoint = "multiAddress/" + winner
					}
					_, published := d.Configs["skupper-router"].Bridges.TcpListeners[endpoint]
					assert.Assert(t, published)
					return d
				}
				check("z-incumbent")
				services := s.Services
				s.Services = nil
				check("z-incumbent")
				s.Services = services
				// A Service-only observation must retain the claim, including a
				// restart after Service publication but before router config.
				s.ConfigMaps = nil
				check("z-incumbent")
				for _, listener := range s.Listeners {
					if listener.Name == "z-incumbent" {
						listener.Spec.Host = "moved"
					}
				}
				for _, listener := range s.MultiKeyListeners {
					if listener.Name == "z-incumbent" {
						listener.Spec.Host = "moved"
					}
				}
				moved, err := site.DeriveRouting(s)
				assert.NilError(t, err)
				assert.Equal(t, len(moved.Exposures["shared"].Ports), 1)
				assert.Equal(t, len(moved.Exposures["moved"].Ports), 1)
				if contenderKind == "Listener" {
					assert.NilError(t, moved.Listeners["a-contender"].Err)
				} else {
					assert.NilError(t, moved.MultiKeyListeners["a-contender"].Err)
				}
				if incumbentKind == "Listener" {
					s.Listeners = slices.DeleteFunc(s.Listeners, func(l *skupperv2alpha1.Listener) bool { return l.Name == "z-incumbent" })
				} else {
					s.MultiKeyListeners = slices.DeleteFunc(s.MultiKeyListeners, func(l *skupperv2alpha1.MultiKeyListener) bool { return l.Name == "z-incumbent" })
				}
				check("a-contender")
			})
		}
	}
}

func TestDeriveAliasedServicePortNames(t *testing.T) {
	for _, multiFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("multikey incumbent=%t", multiFirst), func(t *testing.T) {
			definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}}
			ordinary := &skupperv2alpha1.Listener{ObjectMeta: metav1.ObjectMeta{Name: "multiaddress-shared"}, Spec: skupperv2alpha1.ListenerSpec{Host: "shared", Port: 8080, RoutingKey: "ordinary"}}
			multi := &skupperv2alpha1.MultiKeyListener{ObjectMeta: metav1.ObjectMeta{Name: "shared"}, Spec: skupperv2alpha1.MultiKeyListenerSpec{Host: "shared", Port: 8080,
				Strategy: skupperv2alpha1.MultiKeyListenerStrategy{Priority: &skupperv2alpha1.PriorityStrategySpec{RoutingKeys: []string{"first", "second"}}}}}
			config := qdr.InitialConfig("existing", "site-uid", "old", false, 3)
			endpoint, claim := "listener/multiaddress-shared", "Listener multiaddress-shared"
			if multiFirst {
				endpoint, claim = "multiAddress/shared", "MultiKeyListener shared"
			}
			config.Bridges.TcpListeners[endpoint] = qdr.TcpEndpoint{Name: endpoint, Port: "2400"}
			s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{definition},
				Listeners: []*skupperv2alpha1.Listener{ordinary}, MultiKeyListeners: []*skupperv2alpha1.MultiKeyListener{multi},
				ConfigMaps: map[string]*corev1.ConfigMap{"skupper-router": derivedConfigMap(t, definition, "skupper-router", &config)},
				Services: map[string]*corev1.Service{"shared": {
					ObjectMeta: metav1.ObjectMeta{Name: "shared", OwnerReferences: []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: definition.Name, UID: definition.UID}}},
					Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "multiaddress-shared", Port: 8080, Protocol: corev1.ProtocolTCP}}},
				}},
			}
			// Legacy Services have no explicit claimant, only a target and router config.
			s.Services["shared"].Spec.Ports[0].TargetPort.IntVal = 2400
			for _, phase := range []string{"legacy backfill", "Service only", "Service drift"} {
				if phase == "Service drift" {
					s.Services["shared"].Spec.Ports[0].Name = "drifted"
					s.Services["shared"].Spec.Ports[0].Port = 8099
				}
				d, err := site.Derive(s)
				assert.NilError(t, err, phase)
				assert.Equal(t, d.Listeners[ordinary.Name].Err != nil, multiFirst, phase)
				assert.Equal(t, d.MultiKeyListeners[multi.Name].Err == nil, multiFirst, phase)
				for _, object := range d.Native {
					if object.GetKind() == "Service" && object.GetName() == "shared" {
						assert.Equal(t, object.GetAnnotations()["internal.skupper.io/listener-claim-8080"], claim)
						assert.NilError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, s.Services["shared"]))
					}
				}
				s.ConfigMaps = nil
			}
		})
	}
}

func TestDerivePerTargetPortIncumbency(t *testing.T) {
	for _, multiFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("multikey incumbent=%t", multiFirst), func(t *testing.T) {
			definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}}
			definition.Status.Network = []skupperv2alpha1.SiteRecord{{Services: []skupperv2alpha1.ServiceRecord{
				{RoutingKey: "route.shared", Connectors: []string{"remote"}},
				{RoutingKey: "route.z-other", Connectors: []string{"remote"}},
			}}}
			portName := "ordinary"
			if multiFirst {
				portName = "multiaddress-multi"
			}
			s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{definition},
				Listeners: []*skupperv2alpha1.Listener{{ObjectMeta: metav1.ObjectMeta{Name: "ordinary"}, Spec: skupperv2alpha1.ListenerSpec{Host: "base", Port: 8080, RoutingKey: "route", ExposePodsByName: true}}},
				MultiKeyListeners: []*skupperv2alpha1.MultiKeyListener{{ObjectMeta: metav1.ObjectMeta{Name: "multi"}, Spec: skupperv2alpha1.MultiKeyListenerSpec{Host: "shared", Port: 8080,
					Strategy: skupperv2alpha1.MultiKeyListenerStrategy{Priority: &skupperv2alpha1.PriorityStrategySpec{RoutingKeys: []string{"first", "second"}}}}}},
				Services: map[string]*corev1.Service{"shared": {
					ObjectMeta: metav1.ObjectMeta{Name: "shared", OwnerReferences: []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: definition.Name, UID: definition.UID}}},
					Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: portName, Port: 8080, Protocol: corev1.ProtocolTCP}}},
				}},
			}
			d, err := site.DeriveRouting(s)
			assert.NilError(t, err)
			assert.Equal(t, d.Listeners["ordinary"].Err != nil, multiFirst)
			assert.Equal(t, d.MultiKeyListeners["multi"].Err == nil, multiFirst)
			assert.Equal(t, len(d.Exposures["shared"].Ports), 1)
			assert.Equal(t, d.Exposures["shared"].Ports[portName].Port, 8080)
			assert.Equal(t, d.Exposures["base"].Ports["ordinary"].Port, 8080)
			assert.Equal(t, d.Exposures["z-other"].Ports["ordinary"].Port, 8080)
			definition.Status.Network = nil
			d, err = site.DeriveRouting(s)
			assert.NilError(t, err)
			assert.NilError(t, d.Listeners["ordinary"].Err)
			assert.NilError(t, d.MultiKeyListeners["multi"].Err)
			assert.Equal(t, len(d.Exposures["shared"].Ports), 1)
			assert.Equal(t, d.Exposures["shared"].Ports["multiaddress-multi"].Port, 8080)
		})
	}
}

func TestDeriveReservedLocalService(t *testing.T) {
	definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}}
	for _, host := range []string{"", "skupper-router-local", "application"} {
		s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{definition},
			Listeners: []*skupperv2alpha1.Listener{{ObjectMeta: metav1.ObjectMeta{Name: "listener", Namespace: "test"}, Spec: skupperv2alpha1.ListenerSpec{Host: host, Port: 80, RoutingKey: "route"}}},
			Services:  map[string]*corev1.Service{host: {ObjectMeta: metav1.ObjectMeta{Name: host, Namespace: "test", OwnerReferences: []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: definition.Name, UID: definition.UID}}}}},
		}
		d, err := site.DeriveRouting(s)
		assert.NilError(t, err)
		if host == "" || host == "skupper-router-local" {
			assert.Assert(t, d.Listeners["listener"].Err != nil)
			assert.Equal(t, len(d.Exposures), 0)
		} else {
			assert.NilError(t, d.Listeners["listener"].Err)
			assert.Equal(t, d.Exposures[host].Ports["listener"].Port, 80)
		}
	}
	for _, host := range []string{"skupper-router-local", "application"} {
		definition := definition.DeepCopy()
		definition.Status.Network = []skupperv2alpha1.SiteRecord{{Services: []skupperv2alpha1.ServiceRecord{{RoutingKey: "route." + host, Connectors: []string{"remote"}}}}}
		s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{definition},
			Listeners: []*skupperv2alpha1.Listener{{ObjectMeta: metav1.ObjectMeta{Name: "named", Namespace: "test"}, Spec: skupperv2alpha1.ListenerSpec{Host: "unused", Port: 80, RoutingKey: "route", ExposePodsByName: true}}},
			MultiKeyListeners: []*skupperv2alpha1.MultiKeyListener{{ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "test"}, Spec: skupperv2alpha1.MultiKeyListenerSpec{Host: host, Port: 81,
				Strategy: skupperv2alpha1.MultiKeyListenerStrategy{Priority: &skupperv2alpha1.PriorityStrategySpec{RoutingKeys: []string{"one", "two"}}}}}},
		}
		d, err := site.DeriveRouting(s)
		assert.NilError(t, err)
		if host == "skupper-router-local" {
			assert.Assert(t, d.Listeners["named"].Err != nil)
			assert.Assert(t, d.MultiKeyListeners["multi"].Err != nil)
			assert.Equal(t, len(d.Exposures), 0)
		} else {
			assert.NilError(t, d.Listeners["named"].Err)
			assert.NilError(t, d.MultiKeyListeners["multi"].Err)
			assert.Equal(t, len(d.Exposures[host].Ports), 2)
		}
	}
}

func TestDeriveMultiKeyListenerConflicts(t *testing.T) {
	definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}}
	for _, scenario := range []string{"foreign service", "replacement owner", "owned service", "listener collision", "multikey collision", "distinct ports"} {
		t.Run(scenario, func(t *testing.T) {
			multi := &skupperv2alpha1.MultiKeyListener{ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "test"}, Spec: skupperv2alpha1.MultiKeyListenerSpec{
				Host: "shared", Port: 8080, Strategy: skupperv2alpha1.MultiKeyListenerStrategy{Priority: &skupperv2alpha1.PriorityStrategySpec{RoutingKeys: []string{"first", "second"}}},
			}}
			s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{definition}, MultiKeyListeners: []*skupperv2alpha1.MultiKeyListener{multi}}
			config := qdr.InitialConfig("existing", "site-uid", "old", false, 3)
			s.ConfigMaps = map[string]*corev1.ConfigMap{"skupper-router": derivedConfigMap(t, definition, "skupper-router", &config)}
			wantError := false
			switch scenario {
			case "foreign service", "replacement owner", "owned service":
				service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "test"}}
				if scenario != "foreign service" {
					service.OwnerReferences = []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: definition.Name, UID: definition.UID}}
					if scenario == "replacement owner" {
						service.OwnerReferences[0].UID = "old-site-uid"
					}
				}
				s.Services = map[string]*corev1.Service{"shared": service}
				wantError = scenario != "owned service"
			case "listener collision", "distinct ports":
				port := 8080
				if scenario == "distinct ports" {
					port = 8081
				}
				s.Listeners = []*skupperv2alpha1.Listener{{ObjectMeta: metav1.ObjectMeta{Name: "good", Namespace: "test"}, Spec: skupperv2alpha1.ListenerSpec{Host: "shared", Port: port, RoutingKey: "good"}}}
				wantError = scenario == "listener collision"
			case "multikey collision":
				winner := multi.DeepCopy()
				winner.Name = "a-first"
				s.MultiKeyListeners = append(s.MultiKeyListeners, winner)
				wantError = true
			}
			d, err := site.Derive(s)
			assert.NilError(t, err, "one invalid definition must not fail the Site")
			assert.Equal(t, d.MultiKeyListeners["multi"].Err != nil, wantError)
			config = *d.Configs["skupper-router"]
			_, published := config.Bridges.TcpListeners["multiAddress/multi"]
			assert.Equal(t, published, !wantError)
			if wantError {
				assert.Equal(t, len(config.Bridges.ListenerAddresses), 2*len(s.MultiKeyListeners)-2)
				if exposure := d.Exposures["shared"]; exposure != nil {
					_, exposed := exposure.Ports["multiaddress-multi"]
					assert.Assert(t, !exposed)
				}
			} else {
				assert.Equal(t, config.Bridges.ListenerAddresses["multi/first"].Value, 1)
				assert.Equal(t, config.Bridges.ListenerAddresses["multi/second"].Value, 0)
			}
			if len(s.Listeners) != 0 {
				assert.NilError(t, d.Listeners["good"].Err)
				_, published := config.Bridges.TcpListeners["listener/good"]
				assert.Assert(t, published)
				assert.Equal(t, len(d.Exposures["shared"].Ports), map[bool]int{true: 1, false: 2}[wantError])
			}
			if scenario == "multikey collision" {
				assert.NilError(t, d.MultiKeyListeners["a-first"].Err)
			}
		})
	}
}

func TestDeriveSecondaryConfigOwnership(t *testing.T) {
	for _, ha := range []bool{false, true} {
		for _, owned := range []bool{false, true} {
			for _, marked := range []bool{false, true} {
				t.Run(fmt.Sprintf("ha=%t/owned=%t/marked=%t", ha, owned, marked), func(t *testing.T) {
					definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}, Spec: skupperv2alpha1.SiteSpec{HA: ha}}
					config := qdr.InitialConfig("surviving-secondary", "site-uid", "old", false, 3)
					config.Bridges.TcpListeners["listener/listen"] = qdr.TcpEndpoint{Name: "listener/listen", Port: "2409"}
					cm := derivedConfigMap(t, definition, "skupper-router-2", &config)
					if !owned {
						cm.OwnerReferences = nil
						cm.Data = map[string]string{"unrelated": "not a router config"}
					}
					if !marked {
						cm.Labels = nil
					}
					s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true}, Sites: []*skupperv2alpha1.Site{definition},
						ConfigMaps: map[string]*corev1.ConfigMap{"skupper-router-2": cm},
						Listeners:  []*skupperv2alpha1.Listener{{ObjectMeta: metav1.ObjectMeta{Name: "listen"}, Spec: skupperv2alpha1.ListenerSpec{Host: "app", Port: 8080, RoutingKey: "app"}}},
					}
					d, err := site.Derive(s)
					if ha && !owned {
						assert.ErrorContains(t, err, "conflicting ownership")
						return
					}
					assert.NilError(t, err)
					assert.NilError(t, d.Listeners["listen"].Err)
					assert.Equal(t, d.Configs["skupper-router-2"] != nil, ha)
					if owned {
						assert.Equal(t, d.Configs["skupper-router"].Bridges.TcpListeners["listener/listen"].Port, "2409", "retiring owned HA output still supplies durable allocations")
					}
				})
			}
		}
	}
}

func TestDeriveAccessSettings(t *testing.T) {
	access := &skupperv2alpha1.RouterAccess{ObjectMeta: metav1.ObjectMeta{Name: "access", Namespace: "test", UID: "access-uid"}, Spec: skupperv2alpha1.RouterAccessSpec{Roles: []skupperv2alpha1.RouterAccessRole{{Name: "edge", Port: 45671}}}}
	s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true},
		Sites: []*skupperv2alpha1.Site{{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}}}, RouterAccesses: []*skupperv2alpha1.RouterAccess{access}}
	for _, settings := range []map[string]string{{}, {"ingress-class": "first", "custom": "keep"}, {"ingress-class": "second"}, {}, nil} {
		access.Spec.Settings = settings
		d, err := site.Derive(s)
		assert.NilError(t, err)
		assert.Equal(t, len(d.Accesses), 1)
		if len(settings) == 0 {
			assert.Assert(t, d.Accesses[0].Spec.Settings == nil, "authored empty settings must match API omission")
		} else {
			assert.DeepEqual(t, d.Accesses[0].Spec.Settings, settings)
		}
	}
}

func TestDeriveInfrastructure(t *testing.T) {
	definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: "site-uid"}, Spec: skupperv2alpha1.SiteSpec{HA: true, LinkAccess: "default"}}
	metadata := labels.NewLabelsAndAnnotations("controller")
	for _, entry := range []struct{ name, selector, value string }{
		{"a", "skupper.io/component=router", "first"},
		{"z", "precedence=first", "last"},
	} {
		assert.NilError(t, metadata.Update("controller/"+entry.name, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "controller", Name: entry.name, Labels: map[string]string{"skupper.io/label-template": "true", "precedence": entry.value}},
			Data:       map[string]string{"kind": "Deployment", "labelSelector": entry.selector, "includePods": "true"},
		}))
	}
	image := skuppertypes.ImageDetails{Name: "example.invalid/router:test", PullPolicy: "IfNotPresent"}
	s := site.Snapshot{Namespace: "test", SnapshotParameters: site.SnapshotParameters{Controlled: true, Metadata: metadata, RouterImage: image, AdaptorImage: image}, Sites: []*skupperv2alpha1.Site{definition}}
	d, err := site.Derive(s)
	assert.NilError(t, err)
	assert.Equal(t, len(d.Accesses), 2)
	assert.Equal(t, len(d.Certificates), 3)
	assert.Equal(t, len(d.Native), 6, "two HA Deployments, one local Service, SA, Role and RoleBinding")
	assert.DeepEqual(t, d.Certificates[2].Spec.Hosts, []string{"skupper-router-local", "skupper-router-local.test", "skupper-router-local.test.svc.cluster.local"})
	assert.Equal(t, d.DefaultAccess.Spec.TlsCredentials, "skupper-site-server")
	assert.Equal(t, len(s.RouterAccesses), 0, "implicit access derivation must not mutate input")
	for _, object := range d.Native {
		assert.Equal(t, object.GetOwnerReferences()[0].UID, definition.UID)
		if object.GetKind() == "Deployment" {
			assert.Equal(t, object.GetLabels()["precedence"], "last")
			podLabels, _, err := unstructured.NestedStringMap(object.Object, "spec", "template", "metadata", "labels")
			assert.NilError(t, err)
			assert.Equal(t, podLabels["precedence"], "last")
		}
		if object.GetKind() == "RoleBinding" {
			group, _, err := unstructured.NestedString(object.Object, "roleRef", "apiGroup")
			assert.NilError(t, err)
			assert.Equal(t, group, "rbac.authorization.k8s.io")
		}
	}
	// Reevaluate policy on copied final metadata: intermediate template changes
	// must neither create drift nor claim independently managed labels.
	s.Native = map[schema.GroupVersionResource]map[string]*unstructured.Unstructured{{Group: "apps", Version: "v1", Resource: "deployments"}: {}}
	for _, object := range d.Native {
		if object.GetKind() == "Deployment" {
			observed := object.DeepCopy()
			values := observed.GetLabels()
			values["external"] = "preserve"
			observed.SetLabels(values)
			s.Native[schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}][object.GetName()] = observed
		}
	}
	repeated, err := site.Derive(s)
	assert.NilError(t, err)
	assert.DeepEqual(t, repeated.Native, d.Native)
	definition.Spec.ServiceAccount = "external-sa"
	custom, err := site.Derive(s)
	assert.NilError(t, err)
	assert.Equal(t, len(custom.Native), 3, "custom SA must not cause optional RBAC/SA authoring")
}
