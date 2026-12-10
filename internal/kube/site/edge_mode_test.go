package site_test

import (
	"strconv"
	"testing"

	"github.com/skupperproject/skupper/internal/kube/site"
	"github.com/skupperproject/skupper/internal/qdr"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func linkedSnapshot(edge bool, endpoints []skupperv2alpha1.Endpoint) site.Snapshot {
	return site.Snapshot{
		Namespace: "east", SnapshotParameters: site.SnapshotParameters{Controlled: true},
		Sites:   []*skupperv2alpha1.Site{{ObjectMeta: metav1.ObjectMeta{Name: "east", Namespace: "east", UID: "east-uid"}, Spec: skupperv2alpha1.SiteSpec{Edge: edge}}},
		Links:   []*skupperv2alpha1.Link{{ObjectMeta: metav1.ObjectMeta{Name: "to-west"}, Spec: skupperv2alpha1.LinkSpec{TlsCredentials: "west-tls", Endpoints: endpoints}}},
		Secrets: map[string]*corev1.Secret{"west-tls": {ObjectMeta: metav1.ObjectMeta{Name: "west-tls"}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"ca.crt": []byte("public-ca")}}},
	}
}

func TestDeriveRoutingUpdatesConnectorWhenEdgeChanges(t *testing.T) {
	for _, edge := range []bool{false, true} {
		t.Run("edge="+strconv.FormatBool(edge), func(t *testing.T) {
			s := linkedSnapshot(edge, []skupperv2alpha1.Endpoint{
				{Name: "inter-router", Host: "interior.west.example", Port: "55671"},
				{Name: "edge", Host: "edge.west.example", Port: "45671"},
			})
			for range 3 {
				desired, err := site.DeriveRouting(s)
				assert.NilError(t, err)
				config := desired.Configs["skupper-router"]
				connector := config.Connectors["to-west"]
				if s.Sites[0].Spec.Edge {
					assert.Equal(t, config.Metadata.Mode, qdr.Mode(qdr.ModeEdge))
					assert.Equal(t, connector.Role, qdr.Role(qdr.RoleEdge))
					assert.Equal(t, connector.Host, "edge.west.example")
					assert.Equal(t, connector.Port, "45671")
				} else {
					assert.Equal(t, config.Metadata.Mode, qdr.Mode(qdr.ModeInterior))
					assert.Equal(t, connector.Role, qdr.Role(qdr.RoleInterRouter))
					assert.Equal(t, connector.Host, "interior.west.example")
					assert.Equal(t, connector.Port, "55671")
				}
				s.ConfigMaps = map[string]*corev1.ConfigMap{"skupper-router": derivedConfigMap(t, s.Sites[0], "skupper-router", config)}
				s.Sites[0].Spec.Edge = !s.Sites[0].Spec.Edge
			}
		})
	}
}

func TestDeriveRoutingRemovesConnectorWithoutMatchingEndpoint(t *testing.T) {
	for _, tc := range []struct {
		role string
		edge bool
	}{
		{role: "inter-router", edge: false},
		{role: "edge", edge: true},
	} {
		t.Run(tc.role, func(t *testing.T) {
			s := linkedSnapshot(tc.edge, []skupperv2alpha1.Endpoint{{Name: tc.role, Host: "west.example", Port: "45671"}})
			before, err := site.DeriveRouting(s)
			assert.NilError(t, err)
			config := before.Configs["skupper-router"]
			_, present := config.Connectors["to-west"]
			assert.Assert(t, present)
			s.ConfigMaps = map[string]*corev1.ConfigMap{"skupper-router": derivedConfigMap(t, s.Sites[0], "skupper-router", config)}
			s.Sites[0].Spec.Edge = !s.Sites[0].Spec.Edge
			after, err := site.DeriveRouting(s)
			assert.NilError(t, err)
			_, present = after.Configs["skupper-router"].Connectors["to-west"]
			assert.Assert(t, !present)
		})
	}
}
