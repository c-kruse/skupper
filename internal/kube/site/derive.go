package site

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/secrets"
	internalnetwork "github.com/skupperproject/skupper/internal/network"
	"github.com/skupperproject/skupper/internal/ports"
	"github.com/skupperproject/skupper/internal/qdr"
	internalsite "github.com/skupperproject/skupper/internal/site"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubelabels "k8s.io/apimachinery/pkg/labels"
)

// BindingObservation is desired status data, not a condition with a hidden
// timestamp. The executor adds conditions only after confirming its writes.
type BindingObservation struct {
	Err          error
	SelectedPods []skupperv2alpha1.PodDetails
}

type RoutingDesired struct {
	Authorized         bool
	Site               *skupperv2alpha1.Site
	Groups             []string
	Configs            map[string]*qdr.RouterConfig
	Exposures          ExposedPorts
	TLSSecrets         map[string]*corev1.Secret
	Listeners          map[string]BindingObservation
	Connectors         map[string]BindingObservation
	MultiKeyListeners  map[string]BindingObservation
	Attached           map[string]BindingObservation
	Bindings           map[string]BindingObservation
	Links              map[string]BindingObservation
	RouterAccessErrors map[string]error
	Network            []skupperv2alpha1.SiteRecord
	NetworkError       error
	RouterPods         []*corev1.Pod
	portClaims         map[string]string
}

const listenerClaimAnnotationPrefix = "internal.skupper.io/listener-claim-"

func compareDefinition(a, b metav1.Object) int {
	if order := a.GetCreationTimestamp().Compare(b.GetCreationTimestamp().Time); order != 0 {
		return order
	}
	if order := cmp.Compare(a.GetNamespace(), b.GetNamespace()); order != 0 {
		return order
	}
	if order := cmp.Compare(a.GetName(), b.GetName()); order != 0 {
		return order
	}
	return cmp.Compare(a.GetUID(), b.GetUID())
}

func soleSiteOwner(object metav1.Object) (metav1.OwnerReference, bool) {
	refs := object.GetOwnerReferences()
	if len(refs) != 1 {
		return metav1.OwnerReference{}, false
	}
	ref := refs[0]
	return ref, ref.APIVersion == "skupper.io/v2alpha1" && ref.Kind == "Site" && ref.Name != "" && ref.UID != ""
}

func ownedBySite(object metav1.Object, site *skupperv2alpha1.Site) bool {
	ref, ok := soleSiteOwner(object)
	return ok && site != nil && ref.Name == site.Name && ref.UID == site.UID
}

// ActiveSite retains durable identity, including when the primary ConfigMap
// was deleted but other current-Site infrastructure survives. A stale owner is
// not permission to adopt outputs for a replacement Site. Only when no anchor
// survives do creation time/name/UID deterministically choose a new Site.
func (s Snapshot) ActiveSite() (*skupperv2alpha1.Site, error) {
	if !s.Controlled || len(s.Sites) == 0 {
		return nil, nil
	}
	var anchor *metav1.OwnerReference
	if primary := s.ConfigMaps["skupper-router"]; primary != nil {
		ref, ok := soleSiteOwner(primary)
		if !ok {
			return nil, fmt.Errorf("skupper-router configuration has conflicting ownership")
		}
		anchor = &ref
	} else {
		var outputs []metav1.Object
		for _, cm := range s.ConfigMaps {
			if _, ok := cm.Labels["internal.skupper.io/router-config"]; ok {
				outputs = append(outputs, cm)
			}
		}
		for _, service := range s.Services {
			outputs = append(outputs, service)
		}
		for gvr, inventory := range s.Native {
			for name, object := range inventory {
				if name == "skupper-router" || (gvr.Resource == "deployments" && name == "skupper-router-2") {
					outputs = append(outputs, object)
				}
			}
		}
		for _, object := range outputs {
			ref, ok := soleSiteOwner(object)
			if !ok {
				continue
			}
			if anchor != nil && (anchor.Name != ref.Name || anchor.UID != ref.UID) {
				return nil, fmt.Errorf("surviving Site infrastructure has inconsistent owners")
			}
			anchor = &ref
		}
	}
	if anchor != nil {
		for _, site := range s.Sites {
			if site.Name == anchor.Name && site.UID == anchor.UID {
				if site.DeletionTimestamp != nil {
					return nil, nil
				}
				return site.DeepCopy(), nil
			}
		}
		return nil, fmt.Errorf("surviving Site infrastructure belongs to an absent Site %s", anchor.Name)
	}
	definitions := slices.Clone(s.Sites)
	slices.SortFunc(definitions, func(a, b *skupperv2alpha1.Site) int { return compareDefinition(a, b) })
	for _, site := range definitions {
		if site.DeletionTimestamp == nil {
			return site.DeepCopy(), nil
		}
	}
	return nil, nil
}

// DeriveRouting rebuilds the namespace's complete routing intent. It performs no
// API reads, probes, watcher registration, status writes or publication. Returned
// TLS associations must all be persisted before any returned config is written.
func DeriveRouting(s Snapshot) (RoutingDesired, error) {
	d := RoutingDesired{
		Authorized: s.Controlled, Configs: map[string]*qdr.RouterConfig{},
		Exposures: ExposedPorts{}, TLSSecrets: map[string]*corev1.Secret{},
		Listeners: map[string]BindingObservation{}, Connectors: map[string]BindingObservation{},
		MultiKeyListeners: map[string]BindingObservation{}, Attached: map[string]BindingObservation{},
		Bindings: map[string]BindingObservation{}, Links: map[string]BindingObservation{}, RouterAccessErrors: map[string]error{},
	}
	if !s.Controlled {
		return d, nil
	}
	active, err := s.ActiveSite()
	if err != nil {
		return d, err
	}
	d.Site = active
	if active == nil {
		err := fmt.Errorf("No active site in namespace")
		for _, o := range s.Listeners {
			d.Listeners[o.Name] = BindingObservation{Err: err}
		}
		for _, o := range s.Connectors {
			d.Connectors[o.Name] = BindingObservation{Err: err}
		}
		for _, o := range s.MultiKeyListeners {
			d.MultiKeyListeners[o.Name] = BindingObservation{Err: err}
		}
		for _, o := range s.Bindings {
			d.Bindings[o.Name] = BindingObservation{Err: err}
		}
		for _, o := range s.Links {
			d.Links[o.Name] = BindingObservation{Err: err}
		}
		return d, nil
	}
	if active.Spec.Edge && active.Spec.HA {
		return d, fmt.Errorf("Edge sites cannot have HA enabled")
	}
	if t := active.Spec.LinkAccess; t != "" && t != "none" && t != "default" && !s.AccessTypes[t] {
		return d, fmt.Errorf("Unsupported value for LinkAccess: %s", t)
	}
	d.Groups = []string{"skupper-router"}
	if active.Spec.HA {
		d.Groups = append(d.Groups, "skupper-router-2")
	}
	observed := map[string]*qdr.RouterConfig{}
	for name, cm := range s.ConfigMaps {
		_, marked := cm.Labels["internal.skupper.io/router-config"]
		if !marked && name != "skupper-router" && name != "skupper-router-2" {
			continue
		}
		if !ownedBySite(cm, active) {
			if name == "skupper-router-2" && !active.Spec.HA {
				continue
			}
			return d, fmt.Errorf("router configuration %s has conflicting ownership", name)
		}
		parsed, err := kubeqdr.GetRouterConfigFromConfigMap(cm)
		if err != nil {
			return d, fmt.Errorf("read router configuration %s: %w", name, err)
		}
		if parsed == nil {
			return d, fmt.Errorf("router configuration %s is empty", name)
		}
		observed[name] = parsed
	}
	d.Network = active.DeepCopy().Status.Network
	if cm := s.ConfigMaps["skupper-network-status"]; cm != nil && cm.Data["NetworkStatus"] != "" {
		var status internalnetwork.NetworkStatusInfo
		if err := json.Unmarshal([]byte(cm.Data["NetworkStatus"]), &status); err != nil {
			d.NetworkError = fmt.Errorf("read network status: %w", err)
		} else {
			d.Network = internalnetwork.ExtractSiteRecords(status)
		}
	}
	allocations, err := recoverAllocations(active, s.Version, observed)
	if err != nil {
		return d, err
	}
	accesses := internalsite.RouterAccessMap{}
	for _, access := range s.RouterAccesses {
		for _, role := range access.Spec.Roles {
			allocations.pool.InUse(int(role.GetPort()))
		}
		if active.Spec.Edge {
			d.RouterAccessErrors[access.Name] = fmt.Errorf("RouterAccess is not supported on an edge Site; incoming router connections require an interior Site")
			continue
		}
		accesses[access.Name] = access
	}
	bridges := qdr.NewBridgeConfig()
	profiles := map[string]qdr.SslProfile{}
	addProfile := func(credential string, clientAuth bool) {
		if credential != "" {
			name := internalsite.GetSslProfileName(credential, clientAuth)
			profiles[name] = qdr.ConfigureSslProfile(name, SSL_PROFILE_PATH, clientAuth)
		}
	}
	tlsError := func(name string) error {
		if name == "" || s.credentialSecret(name) != nil {
			return nil
		}
		return fmt.Errorf("TLS credentials secret %q not found", name)
	}
	listeners := slices.Clone(s.Listeners)
	slices.SortFunc(listeners, func(a, b *skupperv2alpha1.Listener) int { return compareDefinition(a, b) })
	multikey := slices.Clone(s.MultiKeyListeners)
	slices.SortFunc(multikey, func(a, b *skupperv2alpha1.MultiKeyListener) int { return compareDefinition(a, b) })
	leaders := map[string]string{}
	d.portClaims = leaders
	durableListeners := map[string]bool{}
	for _, config := range observed {
		for endpoint := range config.Bridges.TcpListeners {
			name, _, _ := strings.Cut(endpoint, "@")
			durableListeners[name] = true
		}
	}
	legacyTargets := map[string]string{}
	if config := observed["skupper-router"]; config != nil {
		for name, endpoint := range config.Bridges.TcpListeners {
			legacyTargets[endpoint.Port] = name
		}
	}
	// Published Service ports retain their claimant across listener types and
	// missing router configuration, but only while its current spec claims them.
	reserve := func(kind, name, portName, host string, port int, protocol corev1.Protocol) {
		claim := kind + " " + name
		key := host + "/" + strconv.Itoa(port)
		prefix := qdr.TcpListenerNamePrefix + name
		if kind == "MultiKeyListener" {
			prefix = "multiAddress/" + name
		}
		service := s.Services[host]
		if service == nil {
			if _, claimed := leaders[key]; !claimed && durableListeners[prefix] {
				leaders[key] = claim
			}
			return
		}
		if !ownedBySite(service, active) {
			return
		}
		if owner := service.Annotations[listenerClaimAnnotationPrefix+strconv.Itoa(port)]; owner != "" {
			if _, claimed := leaders[key]; !claimed && owner == claim {
				leaders[key] = claim
			}
			return
		}
		for _, published := range service.Spec.Ports {
			if published.Name == portName && published.Port == int32(port) && published.Protocol == protocol {
				// Legacy names can alias across kinds. A published router target
				// disambiguates them until the Service gains an explicit claim.
				if endpoint := legacyTargets[published.TargetPort.String()]; endpoint != "" && endpoint != prefix && !strings.HasPrefix(endpoint, prefix+"@") {
					continue
				}
				if _, exists := leaders[key]; !exists {
					leaders[key] = claim
				}
			}
		}
	}
	for _, listener := range listeners {
		reserve("Listener", listener.Name, listener.Name, listener.Spec.Host, listener.Spec.Port, listener.Protocol())
		if listener.Spec.ExposePodsByName {
			for _, target := range findTargetsInNetwork(listener.Spec.RoutingKey+".", d.Network) {
				reserve("Listener", listener.Name, listener.Name, target, listener.Spec.Port, listener.Protocol())
			}
		}
	}
	for _, listener := range multikey {
		reserve("MultiKeyListener", listener.Name, multiKeyListenerPortName(listener.Name), listener.Spec.Host, listener.Spec.Port, corev1.ProtocolTCP)
	}
	for _, listener := range listeners {
		if listener.Spec.Host == "" {
			d.Listeners[listener.Name] = BindingObservation{Err: fmt.Errorf("Listener must define a non-empty spec.host")}
			continue
		}
		service := s.Services[listener.Spec.Host]
		if listener.Spec.Host == "skupper-router-local" || (service != nil && !ownedBySite(service, active)) {
			d.Listeners[listener.Name] = BindingObservation{Err: fmt.Errorf("Service %s already exists in namespace", listener.Spec.Host)}
			continue
		}
		key := listener.Spec.Host + "/" + strconv.Itoa(listener.Spec.Port)
		if leader, exists := leaders[key]; exists && leader != "Listener "+listener.Name {
			d.Listeners[listener.Name] = BindingObservation{Err: fmt.Errorf("%s with host %s and port %d already exists in namespace", leader, listener.Spec.Host, listener.Spec.Port)}
			continue
		}
		leaders[key] = "Listener " + listener.Name
		condition := BindingObservation{Err: tlsError(listener.Spec.TlsCredentials)}
		d.Listeners[listener.Name] = condition
		var targets []string
		if listener.Spec.ExposePodsByName && condition.Err == nil {
			targets = findTargetsInNetwork(listener.Spec.RoutingKey+".", d.Network)
			slices.Sort(targets)
			available := targets[:0]
			var targetErr error
			for _, target := range targets {
				if service := s.Services[target]; target == "skupper-router-local" || (service != nil && !ownedBySite(service, active)) {
					condition.Err = fmt.Errorf("Service %s already exists in namespace", target)
					break
				}
				if leader, exists := leaders[target+"/"+strconv.Itoa(listener.Spec.Port)]; exists && leader != "Listener "+listener.Name {
					targetErr = fmt.Errorf("%s with host %s and port %d already exists in namespace", leader, target, listener.Spec.Port)
					continue
				}
				available = append(available, target)
			}
			targets = available
			d.Listeners[listener.Name] = BindingObservation{Err: firstError(condition.Err, targetErr)}
			if condition.Err != nil {
				continue
			}
		}
		// Per-target exposure augments the ordinary listener and Service; it
		// never replaces them, including when no remote targets currently exist.
		port, err := allocations.get(listener.Name)
		if err != nil {
			return d, err
		}
		d.Exposures.Expose(listener.Spec.Host, Port{Name: listener.Name, Port: listener.Spec.Port, TargetPort: port, Protocol: listener.Protocol()})
		if condition.Err == nil {
			internalsite.UpdateBridgeConfigForListenerWithHostAndPort(active.GetSiteId(), listener, "", port, &bridges)
		}
		if listener.Spec.ExposePodsByName && condition.Err == nil {
			for _, target := range slices.Compact(targets) {
				leaders[target+"/"+strconv.Itoa(listener.Spec.Port)] = "Listener " + listener.Name
				address := listener.Spec.RoutingKey + "." + target
				port, err := allocations.get(address)
				if err != nil {
					return d, err
				}
				d.Exposures.Expose(target, Port{Name: listener.Name, Port: listener.Spec.Port, TargetPort: port, Protocol: listener.Protocol()})
				if listener.Spec.Type == "" || listener.Spec.Type == "tcp" {
					bridges.AddTcpListener(qdr.TcpEndpoint{Name: qdr.TcpListenerNamePrefix + listener.Name + "@" + target, SiteId: active.GetSiteId(), Port: strconv.Itoa(port), Address: address, SslProfile: listener.Spec.TlsCredentials})
				}
			}
		}
		if condition.Err == nil {
			addProfile(listener.Spec.TlsCredentials, true)
		}
	}
	for _, listener := range multikey {
		if listener.Spec.Host == "" {
			d.MultiKeyListeners[listener.Name] = BindingObservation{Err: fmt.Errorf("MultiKeyListener must define a non-empty spec.host")}
			continue
		}
		service := s.Services[listener.Spec.Host]
		if listener.Spec.Host == "skupper-router-local" || (service != nil && !ownedBySite(service, active)) {
			d.MultiKeyListeners[listener.Name] = BindingObservation{Err: fmt.Errorf("Service %s already exists in namespace", listener.Spec.Host)}
			continue
		}
		key := listener.Spec.Host + "/" + strconv.Itoa(listener.Spec.Port)
		if leader, exists := leaders[key]; exists && leader != "MultiKeyListener "+listener.Name {
			d.MultiKeyListeners[listener.Name] = BindingObservation{Err: fmt.Errorf("%s with host %s and port %d already exists in namespace", leader, listener.Spec.Host, listener.Spec.Port)}
			continue
		}
		leaders[key] = "MultiKeyListener " + listener.Name
		port, err := allocations.get(multiKeyListenerPortName(listener.Name))
		if err != nil {
			return d, err
		}
		d.Exposures.Expose(listener.Spec.Host, Port{Name: multiKeyListenerPortName(listener.Name), Port: listener.Spec.Port, TargetPort: port, Protocol: corev1.ProtocolTCP})
		condition := BindingObservation{Err: tlsError(listener.Spec.TlsCredentials)}
		d.MultiKeyListeners[listener.Name] = condition
		if condition.Err == nil {
			internalsite.UpdateBridgeConfigForMultiKeyListenerWithHostAndPort(active.GetSiteId(), listener, "", port, &bridges)
			addProfile(listener.Spec.TlsCredentials, true)
		}
	}
	for _, connector := range s.Connectors {
		condition := BindingObservation{Err: tlsError(connector.Spec.TlsCredentials)}
		if connector.Spec.Host != "" {
			if condition.Err == nil {
				internalsite.UpdateBridgeConfigForConnector(active.GetSiteId(), connector, &bridges)
			}
		} else if connector.Spec.Selector != "" {
			selected, err := s.selectPods(s.Namespace, connector.Spec.Selector, connector.Spec.IncludeNotReadyPods)
			if err != nil {
				condition.Err = err
			} else if len(selected) == 0 && condition.Err == nil {
				condition.Err = fmt.Errorf("No matches for selector")
			}
			if condition.Err == nil {
				for _, pod := range selected {
					internalsite.UpdateBridgeConfigForConnectorToPod(active.GetSiteId(), connector, pod, connector.Spec.ExposePodsByName, &bridges)
				}
			}
		} else {
			condition.Err = fmt.Errorf("Connector must define a non-empty spec.host or spec.selector")
		}
		if tlsError(connector.Spec.TlsCredentials) == nil {
			addProfile(connector.Spec.TlsCredentials, connector.Spec.UseClientCert)
		}
		d.Connectors[connector.Name] = condition
	}
	bindings := map[string]*skupperv2alpha1.AttachedConnectorBinding{}
	for _, binding := range s.Bindings {
		bindings[binding.Name] = binding
		d.Bindings[binding.Name] = BindingObservation{Err: fmt.Errorf("No matching AttachedConnector")}
	}
	for _, definition := range s.Attached {
		// Only the current target derives definition status. Ineligible sources
		// withdraw routing but never authorize a write in the lost namespace.
		if definition.Spec.SiteNamespace != s.Namespace {
			continue
		}
		binding := bindings[definition.Name]
		condition := BindingObservation{}
		switch {
		case !s.SourcesControlled[definition.Namespace]:
			if binding != nil && binding.Spec.ConnectorNamespace == definition.Namespace {
				d.Bindings[binding.Name] = BindingObservation{Err: fmt.Errorf("AttachedConnector namespace is not controlled")}
			}
			continue
		case binding == nil:
			condition.Err = fmt.Errorf("No matching AttachedConnectorBinding in site namespace")
		case binding.Spec.ConnectorNamespace != definition.Namespace:
			condition.Err = fmt.Errorf("AttachedConnectorBinding %s/%s does not allow AttachedConnector in %s (only %s)", binding.Namespace, binding.Name, definition.Namespace, binding.Spec.ConnectorNamespace)
		default:
			condition.Err = tlsError(definition.Spec.TlsCredentials)
			selected, err := s.selectPods(definition.Namespace, definition.Spec.Selector, definition.Spec.IncludeNotReadyPods)
			condition.SelectedPods = selected
			if err != nil {
				condition.Err = err
			} else if len(selected) == 0 && condition.Err == nil {
				condition.Err = fmt.Errorf("No matches for selector")
			}
			if condition.Err == nil {
				connector := attachedConnectorAsConnector(definition, binding)
				for _, pod := range selected {
					internalsite.UpdateBridgeConfigForConnectorToPod(active.GetSiteId(), connector, pod, binding.Spec.ExposePodsByName, &bridges)
				}
				addProfile(definition.Spec.TlsCredentials, definition.Spec.UseClientCert)
			}
			d.Bindings[binding.Name] = condition
		}
		d.Attached[definition.Namespace+"/"+definition.Name] = condition
	}
	for i, group := range d.Groups {
		config := initialRouterConfig(active, s.Version)
		if previous := observed[group]; previous != nil {
			config.Metadata = previous.Metadata
			config.Addresses = maps.Clone(previous.Addresses)
			config.LogConfig = maps.Clone(previous.LogConfig)
			config.SiteConfig = previous.SiteConfig
			for name, connector := range previous.Connectors {
				if strings.HasPrefix(name, "auto-mesh") {
					config.Connectors[name] = connector
					if profile, ok := previous.SslProfiles[connector.SslProfile]; ok {
						config.SslProfiles[profile.Name] = profile
					}
					if profile, ok := previous.ProxyProfiles[connector.ProxyProfile]; ok {
						config.ProxyProfiles[profile.Name] = profile
					}
				}
			}
		}
		if active.Spec.Edge {
			config.Metadata.Mode = qdr.ModeEdge
		} else {
			config.Metadata.Mode = qdr.ModeInterior
		}
		config.Metadata.DataConnectionCount = active.Spec.GetRouterDataConnectionCount()
		config.Bridges = qdr.NewBridgeConfigCopy(bridges)
		for name, profile := range profiles {
			config.SslProfiles[name] = profile
		}
		accesses.DesiredConfigWithAvailableCredentials(d.Groups[:i], SSL_PROFILE_PATH, func(name string) bool { return s.credentialSecret(name) != nil }).Apply(config)
		for _, link := range s.Links {
			condition := BindingObservation{Err: tlsError(link.Spec.TlsCredentials)}
			var proxy *internalsite.ProxyConfig
			if name := link.Spec.GetProxyConfiguration(); name != "" {
				if secret := s.Secrets[name]; secret != nil {
					proxy = &internalsite.ProxyConfig{Host: string(secret.Data["host"]), Port: string(secret.Data["port"]), User: string(secret.Data["username"]), ProfilePath: PROXY_PROFILE_PATH}
				} else {
					condition.Err = fmt.Errorf("Secret not found for proxy configuration")
				}
			}
			if condition.Err == nil {
				configured := internalsite.NewLink(link.Name, SSL_PROFILE_PATH, proxy)
				configured.Update(link)
				configured.Apply(config)
			}
			d.Links[link.Name] = condition
		}
		config.RemoveUnreferencedSslProfiles()
		d.Configs[group] = config
	}
	if err := d.deriveTLS(s, observed); err != nil {
		return d, err
	}
	for _, pod := range s.Pods[PodSubscription{Namespace: s.Namespace, Selector: "skupper.io/component=router,skupper.io/type=site"}] {
		if pod.Namespace == s.Namespace && pod.Labels["skupper.io/component"] == "router" && pod.Labels["skupper.io/type"] == "site" {
			d.RouterPods = append(d.RouterPods, pod.DeepCopy())
		}
	}
	return d, nil
}

func (s Snapshot) credentialSecret(profile string) *corev1.Secret {
	if secret := s.Secrets[profile]; secrets.IsTlsCredentialSecret(secret) {
		return secret
	}
	if strings.HasSuffix(profile, "-profile") {
		if secret := s.Secrets[strings.TrimSuffix(profile, "-profile")]; secrets.IsTlsCredentialSecret(secret) {
			return secret
		}
	}
	return nil
}

func (s Snapshot) selectPods(namespace, selector string, includeNotReady bool) ([]skupperv2alpha1.PodDetails, error) {
	selection, err := kubelabels.Parse(selector)
	if err != nil {
		return nil, err
	}
	var selected []skupperv2alpha1.PodDetails
	for _, pod := range s.Pods[PodSubscription{Namespace: namespace, Selector: selection.String()}] {
		if pod.Namespace == namespace && selection.Matches(kubelabels.Set(pod.Labels)) && pod.DeletionTimestamp == nil && isPodRunning(pod) && (includeNotReady || isPodReady(pod)) {
			selected = append(selected, skupperv2alpha1.PodDetails{UID: string(pod.UID), Name: pod.Name, IP: pod.Status.PodIP})
		}
	}
	slices.SortFunc(selected, func(a, b skupperv2alpha1.PodDetails) int {
		if order := cmp.Compare(a.Name, b.Name); order != 0 {
			return order
		}
		return cmp.Compare(a.UID, b.UID)
	})
	return selected, nil
}

type portAssignments struct {
	keys map[string]int
	pool *ports.FreePorts
}

func recoverAllocations(site *skupperv2alpha1.Site, version string, configs map[string]*qdr.RouterConfig) (*portAssignments, error) {
	p := &portAssignments{keys: map[string]int{}, pool: ports.NewFreePorts()}
	for _, listener := range initialRouterConfig(site, version).Listeners {
		p.pool.InUse(int(listener.Port))
	}
	names := slices.Sorted(maps.Keys(configs))
	slices.SortStableFunc(names, func(a, b string) int {
		if a == b {
			return 0
		}
		if a == "skupper-router" {
			return -1
		}
		if b == "skupper-router" {
			return 1
		}
		return cmp.Compare(a, b)
	})
	// Canonical primary wins differing group observations; all observed ports
	// remain reserved until the corresponding durable configs have converged.
	used := map[int]string{}
	for _, name := range names {
		config := configs[name]
		for _, listener := range config.Listeners {
			p.pool.InUse(int(listener.Port))
		}
		for _, name := range slices.Sorted(maps.Keys(config.Bridges.TcpListeners)) {
			listener := config.Bridges.TcpListeners[name]
			port, err := strconv.Atoi(listener.Port)
			if err != nil || port < 1 || port > 65535 {
				return nil, fmt.Errorf("invalid durable listener port %q", listener.Port)
			}
			p.pool.InUse(port)
			key := qdr.PortMappingKey(listener)
			if _, exists := p.keys[key]; exists {
				continue
			}
			if previous, exists := used[port]; exists && previous != key {
				return nil, fmt.Errorf("durable listener port %d has conflicting allocations", port)
			}
			p.keys[key], used[port] = port, key
		}
	}
	return p, nil
}

func (p *portAssignments) get(key string) (int, error) {
	if port, ok := p.keys[key]; ok {
		return port, nil
	}
	port, err := p.pool.NextFreePort()
	if err == nil {
		p.keys[key] = port
	}
	return port, err
}

func (d *RoutingDesired) deriveTLS(s Snapshot, observed map[string]*qdr.RouterConfig) error {
	bySecret := map[string]map[string]qdr.SslProfile{}
	for _, config := range d.Configs {
		for name, profile := range config.SslProfiles {
			secret := s.credentialSecret(name)
			if secret == nil {
				continue
			}
			if bySecret[secret.Name] == nil {
				bySecret[secret.Name] = map[string]qdr.SslProfile{}
			}
			for _, previous := range observed {
				old := previous.SslProfiles[name]
				profile.Ordinal = max(profile.Ordinal, old.Ordinal)
				profile.OldestValidOrdinal = max(profile.OldestValidOrdinal, old.OldestValidOrdinal)
			}
			bySecret[secret.Name][name] = profile
		}
	}
	prior := uint64(2)
	if value, err := strconv.ParseUint(d.Site.Spec.Settings["tls-prior-valid-revisions"], 10, 64); err == nil {
		prior = value
	}
	for _, name := range slices.Sorted(maps.Keys(bySecret)) {
		secret, profiles, err := secrets.PlanTLSProfiles(s.Secrets[name], bySecret[name], prior)
		if err != nil {
			return fmt.Errorf("derive TLS revisions for %s: %w", name, err)
		}
		d.TLSSecrets[name] = secret
		for _, config := range d.Configs {
			for name, resolved := range profiles {
				if profile, ok := config.SslProfiles[name]; ok {
					profile.Ordinal, profile.OldestValidOrdinal = resolved.Ordinal, resolved.OldestValidOrdinal
					config.SslProfiles[name] = profile
				}
			}
		}
	}
	return nil
}
