package api

import (
	"strings"

	"github.com/skupperproject/skupper/internal/qdr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type tlsPolicyOverride struct {
	kind, name, endpoint string
	policy               qdr.TlsPolicy
}

type TLSPolicies struct {
	defaults  *qdr.TlsPolicy
	overrides []tlsPolicyOverride
}

func (s *SiteState) ResolveTLSPolicies() (TLSPolicies, error) {
	var policies TLSPolicies
	resolve := func(name, source string, conditions *[]metav1.Condition, generation int64) (*qdr.TlsPolicy, error) {
		return ResolveTLSPolicy(s.GetNamespace(), name, source, s.ConfigMaps[name], conditions, generation)
	}
	sitePolicy := s.Site.Spec.Settings[TLSPolicySetting]
	var err error
	policies.defaults, err = resolve(sitePolicy, "Site", &s.Site.Status.Conditions, s.Site.Generation)
	if err != nil {
		return policies, err
	}
	endpoint := func(kind, name string, keys []string, eligible bool, settings map[string]string, conditions *[]metav1.Condition, generation int64) error {
		ref, source := settings[TLSPolicySetting], "endpoint"
		if ref == "" {
			ref, source = sitePolicy, "Site"
		}
		if !eligible {
			ref = ""
		}
		policy, err := resolve(ref, source, conditions, generation)
		if err == nil && policy != nil && source == "endpoint" {
			for _, key := range keys {
				policies.overrides = append(policies.overrides, tlsPolicyOverride{kind, name, key, *policy})
			}
		}
		return err
	}
	for _, r := range s.RouterAccesses {
		var keys []string
		for _, role := range r.Spec.Roles {
			keys = append(keys, r.Name+"-"+role.Name)
		}
		if err := endpoint("routerAccess", r.Name, keys, r.Spec.TlsCredentials != "" && len(keys) > 0, r.Spec.Settings, &r.Status.Conditions, r.Generation); err != nil {
			return policies, err
		}
	}
	for _, r := range s.Links {
		if err := endpoint("link", r.Name, []string{r.Name}, r.Spec.TlsCredentials != "", r.Spec.Settings, &r.Status.Conditions, r.Generation); err != nil {
			return policies, err
		}
	}
	for _, r := range s.Listeners {
		if err := endpoint("listener", r.Name, []string{qdr.TcpListenerNamePrefix + r.Name}, r.Spec.TlsCredentials != "", r.Spec.Settings, &r.Status.Conditions, r.Generation); err != nil {
			return policies, err
		}
	}
	for _, r := range s.Connectors {
		if err := endpoint("connector", r.Name, []string{qdr.TcpConnectorNamePrefix + r.Name + "@" + r.Spec.Host}, r.Spec.TlsCredentials != "", r.Spec.Settings, &r.Status.Conditions, r.Generation); err != nil {
			return policies, err
		}
	}
	for _, r := range s.MultiKeyListeners {
		if err := endpoint("multiKeyListener", r.Name, []string{"multiAddress/" + r.Name}, r.Spec.TlsCredentials != "", r.Spec.Settings, &r.Status.Conditions, r.Generation); err != nil {
			return policies, err
		}
	}
	return policies, nil
}

func (p TLSPolicies) Apply(config *qdr.RouterConfig) {
	if p.defaults != nil {
		for name, profile := range config.SslProfiles {
			profile.TlsPolicy = *p.defaults
			config.SslProfiles[name] = profile
		}
	}
	for _, override := range p.overrides {
		profileName := func(base string) string {
			profile, ok := config.SslProfiles[base]
			if !ok {
				return base
			}
			// Isolate overrides without creating or rewriting credentials.
			suffix := "@" + override.kind + "." + override.name
			profile.Name = strings.TrimSuffix(base, suffix) + suffix
			profile.TlsPolicy = override.policy
			config.SslProfiles[profile.Name] = profile
			return profile.Name
		}
		key := override.endpoint
		switch override.kind {
		case "routerAccess":
			if e, ok := config.Listeners[key]; ok {
				e.SslProfile = profileName(e.SslProfile)
				config.Listeners[key] = e
			}
		case "link":
			if e, ok := config.Connectors[key]; ok {
				e.SslProfile = profileName(e.SslProfile)
				config.Connectors[key] = e
			}
		case "connector":
			if e, ok := config.Bridges.TcpConnectors[key]; ok {
				e.SslProfile = profileName(e.SslProfile)
				config.Bridges.TcpConnectors[key] = e
			}
		default:
			if e, ok := config.Bridges.TcpListeners[key]; ok {
				e.SslProfile = profileName(e.SslProfile)
				config.Bridges.TcpListeners[key] = e
			}
		}
	}
	if len(p.overrides) > 0 {
		config.RemoveUnreferencedSslProfiles()
	}
}
