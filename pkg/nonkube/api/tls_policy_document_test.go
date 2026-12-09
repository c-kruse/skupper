package api

import (
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParseTLSPolicy(t *testing.T) {
	policy, err := ParseTLSPolicy([]byte(`minVersion: "1.2"
maxVersion: "1.3"
cipherList: "ECDHE+AESGCM:!aNULL"
tls13CipherSuites: [TLS_AES_256_GCM_SHA384]
groups: [X25519MLKEM768, X25519]
signatureAlgorithms: [rsa_pss_rsae_sha256]
`))
	assert.NilError(t, err)
	assert.DeepEqual(t, &TLSPolicy{
		MinVersion: "1.2", MaxVersion: "1.3", CipherList: "ECDHE+AESGCM:!aNULL",
		TLS13CipherSuites: []string{"TLS_AES_256_GCM_SHA384"},
		Groups:            []string{"X25519MLKEM768", "X25519"}, SignatureAlgorithms: []string{"rsa_pss_rsae_sha256"},
	}, policy)
	router := policy.RouterPolicy()
	assert.Equal(t, router.Ciphers, "ECDHE+AESGCM:!aNULL")
	assert.Equal(t, router.TLS13CipherSuites, "TLS_AES_256_GCM_SHA384")
	assert.Equal(t, router.Groups, "X25519MLKEM768:X25519")
	assert.Equal(t, router.SignatureAlgorithms, "rsa_pss_rsae_sha256")
	assert.Equal(t, router.MinProtocol, "TLSv1.2")
	assert.Equal(t, router.MaxProtocol, "TLSv1.3")

	for _, tc := range []struct{ name, yaml, message string }{
		{"unknown field alongside valid field", "minVersion: '1.3'\ngropus: [X25519]", "gropus"},
		{"duplicate field", "groups: [P-256]\ngroups: [X25519]", "already defined"},
		{"second document", "{}\n---\n{}", "exactly one"},
		{"null document", "null", "YAML mapping"},
		{"inverted bounds", "minVersion: '1.3'\nmaxVersion: '1.2'", "greater than"},
		{"unknown version", "minVersion: '2.0'", "unknown TLS version"},
		{"multiple groups in one item", "groups: ['X25519:P-256']", "expected an algorithm name"},
		{"TLS 1.3 expression", "tls13CipherSuites: ['!TLS_AES_256_GCM_SHA384']", "expected an algorithm name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := ParseTLSPolicy([]byte(tc.yaml))
			assert.ErrorContains(t, err, tc.message)
			assert.Assert(t, policy == nil)
		})
	}
}

func TestPolicyRouterVersionBounds(t *testing.T) {
	for _, tc := range []struct{ min, max, minProtocol, maxProtocol string }{
		{"", "", "", ""},
		{"1.0", "", "TLSv1", ""},
		{"1.2", "", "TLSv1.2", ""},
		{"", "1.1", "", "TLSv1.1"},
		{"1.3", "1.3", "TLSv1.3", "TLSv1.3"},
	} {
		policy := TLSPolicy{MinVersion: tc.min, MaxVersion: tc.max}.RouterPolicy()
		assert.Equal(t, policy.MinProtocol, tc.minProtocol, "%q–%q", tc.min, tc.max)
		assert.Equal(t, policy.MaxProtocol, tc.maxProtocol, "%q–%q", tc.min, tc.max)
		assert.Equal(t, policy.Protocols, "")
	}
}

func TestResolveTLSPolicy(t *testing.T) {
	var conditions []metav1.Condition
	cm := &corev1.ConfigMap{Data: map[string]string{"policy.yaml": "minVersion: '1.3'"}}
	policy, err := ResolveTLSPolicy("test", "default", "Site", cm, &conditions, 4)
	assert.NilError(t, err)
	assert.Equal(t, policy.MinProtocol, "TLSv1.3")
	assert.Equal(t, conditions[0].Type, TLSPolicyAccepted)
	assert.Equal(t, conditions[0].Status, metav1.ConditionTrue)
	assert.Equal(t, conditions[0].ObservedGeneration, int64(4))

	cm.Data["policy.yaml"] += "\ngropus: [X25519]"
	policy, err = ResolveTLSPolicy("test", "default", "Site", cm, &conditions, 4)
	assert.ErrorContains(t, err, "gropus")
	assert.Assert(t, policy == nil)
	assert.Equal(t, conditions[0].Status, metav1.ConditionFalse)
	assert.Equal(t, conditions[0].Reason, "InvalidPolicy")

	_, err = ResolveTLSPolicy("test", "default", "Site", nil, &conditions, 4)
	assert.ErrorContains(t, err, "not found")
	assert.Equal(t, conditions[0].Reason, "PolicyNotFound")

	_, err = ResolveTLSPolicy("test", "", "Site", nil, &conditions, 4)
	assert.NilError(t, err)
	assert.Equal(t, len(conditions), 0)
}
