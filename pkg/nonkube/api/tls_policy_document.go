package api

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/skupperproject/skupper/internal/qdr"
	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const TLSPolicySetting = "tlsPolicy"
const TLSPolicyAccepted = "TLSPolicyAccepted"

// ResolveTLSPolicy validates the selected ConfigMap without falling back on error.
func ResolveTLSPolicy(namespace, name, source string, cm *corev1.ConfigMap, conditions *[]metav1.Condition, generation int64) (*qdr.TlsPolicy, error) {
	if name == "" {
		meta.RemoveStatusCondition(conditions, TLSPolicyAccepted)
		return nil, nil
	}
	ref := fmt.Sprintf("ConfigMap %q (%s)", namespace+"/"+name, source)
	condition := metav1.Condition{Type: TLSPolicyAccepted, ObservedGeneration: generation, Status: metav1.ConditionFalse}
	var policy *TLSPolicy
	var err error
	switch {
	case cm == nil:
		condition.Reason = "PolicyNotFound"
		err = fmt.Errorf("TLS policy %s not found", ref)
	case cm.Data["policy.yaml"] == "":
		condition.Reason = "InvalidPolicy"
		err = fmt.Errorf("TLS policy %s has no policy.yaml data", ref)
	default:
		data := []byte(cm.Data["policy.yaml"])
		policy, err = ParseTLSPolicy(data)
		if err != nil {
			condition.Reason = "InvalidPolicy"
			err = fmt.Errorf("rejected policy.yaml in %s: %w", ref, err)
		} else {
			condition.Status = metav1.ConditionTrue
			condition.Reason = "ValidPolicy"
			condition.Message = fmt.Sprintf("Validated policy.yaml in %s (sha256:%x)", ref, sha256.Sum256(data))
		}
	}
	if err != nil {
		condition.Message = err.Error()
	}
	meta.SetStatusCondition(conditions, condition)
	if err != nil {
		return nil, err
	}
	router := policy.RouterPolicy()
	return &router, nil
}

// TLSPolicy controls negotiation on existing TLS endpoints without changing credentials.
// Omitted fields leave the corresponding system defaults in effect.
type TLSPolicy struct {
	MinVersion          string   `yaml:"minVersion,omitempty"`
	MaxVersion          string   `yaml:"maxVersion,omitempty"`
	CipherList          string   `yaml:"cipherList,omitempty"`
	TLS13CipherSuites   []string `yaml:"tls13CipherSuites,omitempty"`
	Groups              []string `yaml:"groups,omitempty"`
	SignatureAlgorithms []string `yaml:"signatureAlgorithms,omitempty"`
}

var tlsAlgorithmName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

var tlsVersions = []string{"1.0", "1.1", "1.2", "1.3"}

func ParseTLSPolicy(data []byte) (*TLSPolicy, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var policy *TLSPolicy
	if err := decoder.Decode(&policy); err != nil {
		return nil, fmt.Errorf("decode TLS policy: %w", err)
	}
	if policy == nil {
		return nil, fmt.Errorf("TLS policy must be a YAML mapping")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("TLS policy must contain exactly one YAML document")
	}
	for _, field := range []struct{ name, value string }{
		{"minVersion", policy.MinVersion}, {"maxVersion", policy.MaxVersion},
	} {
		if field.value != "" && !slices.Contains(tlsVersions, field.value) {
			return nil, fmt.Errorf("%s: unknown TLS version %q", field.name, field.value)
		}
	}
	if policy.MaxVersion != "" && slices.Index(tlsVersions, policy.MinVersion) > slices.Index(tlsVersions, policy.MaxVersion) {
		return nil, fmt.Errorf("minVersion cannot be greater than maxVersion")
	}
	for _, field := range []struct {
		name   string
		values []string
	}{
		{"tls13CipherSuites", policy.TLS13CipherSuites},
		{"groups", policy.Groups},
		{"signatureAlgorithms", policy.SignatureAlgorithms},
	} {
		for _, value := range field.values {
			if !tlsAlgorithmName.MatchString(value) {
				return nil, fmt.Errorf("%s: expected an algorithm name, got %q", field.name, value)
			}
		}
	}
	return policy, nil
}

// RouterPolicy translates a parsed policy to the sslProfile attribute syntax.
func (p TLSPolicy) RouterPolicy() qdr.TlsPolicy {
	return qdr.TlsPolicy{
		MinProtocol:         routerProtocol(p.MinVersion),
		MaxProtocol:         routerProtocol(p.MaxVersion),
		Ciphers:             p.CipherList,
		TLS13CipherSuites:   strings.Join(p.TLS13CipherSuites, ":"),
		Groups:              strings.Join(p.Groups, ":"),
		SignatureAlgorithms: strings.Join(p.SignatureAlgorithms, ":"),
	}
}

func routerProtocol(version string) string {
	switch version {
	case "":
		return ""
	case "1.0":
		return "TLSv1"
	default:
		return "TLSv" + version
	}
}
