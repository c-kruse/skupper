package site

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/skupperproject/skupper/internal/network"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Condition setters (including their timestamps) execute here, not in the pure
// planner. Only successfully returned status observations enter action logs.
func (m *Scope) updateStatuses(ctx context.Context, s Snapshot, d Desired, executionErr error, complete bool, actions []siteActionResult) ([]siteActionResult, error) {
	aggregateErr := errors.Join(executionErr, resultErrors(actions))
	outputErrors := map[string]error{}
	for _, action := range actions {
		if action.err == nil {
			continue
		}
		key := action.kind + "/" + action.name
		outputErrors[key] = errors.Join(outputErrors[key], action.err)
		if action.action != "delete" && action.kind == "ConfigMap" {
			executionErr = firstError(executionErr, action.err)
		}
	}
	portErrors := map[string]error{}
	for _, host := range slices.Sorted(maps.Keys(d.Exposures)) {
		if err := outputErrors["Service/"+host]; err != nil {
			for name := range d.Exposures[host].Ports {
				portErrors[name] = errors.Join(portErrors[name], err)
			}
		}
	}
	var results []siteActionResult
	var statusErr error
	write := func(kind string, before, after runtime.Object) {
		started := time.Now()
		result := siteActionResult{kind: kind, action: "status", outcome: "succeeded"}
		previous, _, err := siteStatus(before)
		var status any
		var conditions []metav1.Condition
		if err == nil {
			status, conditions, err = siteStatus(after)
		}
		if err == nil {
			var current metav1.Object
			current, err = meta.Accessor(after)
			if err == nil {
				result.namespace, result.name = current.GetNamespace(), current.GetName()
				var equal bool
				equal, err = siteStatusesEqual(previous, status)
				if err == nil && equal {
					result.outcome = "unchanged"
				} else if err == nil {
					err = m.allowWrite(s.Namespace)
					if err == nil {
						err = m.allowWrite(current.GetNamespace())
					}
					if err == nil {
						err = observedIdentity(current)
					}
					if err == nil {
						var confirmed runtime.Object
						confirmed, err = m.writeStatus(ctx, after)
						if err == nil {
							_, conditions, err = siteStatus(confirmed)
						}
					}
				}
			}
			if err == nil {
				result.conditions = conditions
			}
		}
		result.err = err
		if err != nil {
			result.outcome = "failed"
			statusErr = errors.Join(statusErr, err)
		}
		result.duration = time.Since(started)
		results = append(results, result)
	}
	counts := &BindingStatus{connectors: map[string][]string{}, listeners: map[string][]string{}}
	counts.populate(d.Network)
	matchingPending := ""
	if complete {
		if !slices.ContainsFunc(d.RouterPods, func(p *corev1.Pod) bool { return p.DeletionTimestamp == nil && isPodRunning(p) && isPodReady(p) }) {
			matchingPending = "Router is not running"
		} else if d.NetworkError != nil {
			matchingPending = "Network status unavailable"
		}
	}
	for _, observed := range s.Listeners {
		object := observed.DeepCopy()
		object.SetConfigured(firstError(d.Listeners[object.Name].Err, portErrors[object.Name], executionErr))
		if complete {
			object.SetHasMatchingConnector(matchingPending == "" && len(counts.connectors[object.Spec.RoutingKey]) != 0)
		}
		if matchingPending != "" {
			setMatchingPending(&object.Status.Status, object.Generation, matchingPending)
		}
		write("Listener", observed, object)
	}
	for _, observed := range s.Connectors {
		object := observed.DeepCopy()
		condition := d.Connectors[object.Name]
		object.Status.SelectedPods = nil
		object.SetConfigured(firstError(condition.Err, executionErr))
		if complete {
			object.SetHasMatchingListener(matchingPending == "" && len(counts.listeners[object.Spec.RoutingKey]) != 0)
		}
		if matchingPending != "" {
			setMatchingPending(&object.Status.Status, object.Generation, matchingPending)
		}
		write("Connector", observed, object)
	}
	for _, observed := range s.MultiKeyListeners {
		object := observed.DeepCopy()
		object.SetConfigured(firstError(d.MultiKeyListeners[object.Name].Err, portErrors[multiKeyListenerPortName(object.Name)], executionErr))
		var reachable []string
		for _, key := range object.GetRoutingKeys() {
			if len(counts.connectors[key]) != 0 {
				reachable = append(reachable, key)
			}
		}
		if complete {
			object.SetHasDestination(len(reachable) != 0)
			object.SetRoutingKeysReachable(reachable)
		}
		write("MultiKeyListener", observed, object)
	}
	for _, observed := range s.Attached {
		if observed.Spec.SiteNamespace != s.Namespace || !s.SourcesControlled[observed.Namespace] {
			continue
		}
		object := observed.DeepCopy()
		condition := d.Attached[object.Namespace+"/"+object.Name]
		if d.Site == nil && condition.Err == nil {
			condition.Err = fmt.Errorf("No active site in namespace")
		}
		object.SetConfigured(firstError(condition.Err, executionErr))
		if complete {
			object.SetSelectedPods(condition.SelectedPods)
		}
		write("AttachedConnector", observed, object)
	}
	for _, observed := range s.Bindings {
		object := observed.DeepCopy()
		object.SetConfigured(firstError(d.Bindings[object.Name].Err, executionErr))
		if complete {
			object.SetHasMatchingListener(len(counts.listeners[object.Spec.RoutingKey]) != 0)
		}
		write("AttachedConnectorBinding", observed, object)
	}
	for _, observed := range s.Links {
		object := observed.DeepCopy()
		object.SetConfigured(firstError(d.Links[object.Name].Err, executionErr))
		if complete && d.Site != nil {
			for _, record := range network.GetLinkRecordsForSite(d.Site.GetSiteId(), d.Network) {
				if record.Name == object.Name {
					object.SetOperational(record.Operational, record.RemoteSiteId, record.RemoteSiteName)
				}
			}
		}
		write("Link", observed, object)
	}
	var endpoints []skupperv2alpha1.Endpoint
	for _, observed := range s.RouterAccesses {
		object := observed.DeepCopy()
		var tlsErr error
		if name := object.Spec.TlsCredentials; name != "" && s.credentialSecret(name) == nil {
			tlsErr = fmt.Errorf("TLS credentials secret %q not found", name)
		}
		accessErr := d.RouterAccessErrors[object.Name]
		err := firstError(accessErr, tlsErr, outputErrors["RouterAccess/"+object.Name], outputErrors["SecuredAccess/"+object.Name], outputErrors["SecuredAccess/"+object.Name+"-2"], executionErr)
		if complete && d.Site == nil {
			err = errors.Join(err, fmt.Errorf("No active site in namespace"))
		}
		if complete && accessErr != nil {
			for _, endpoint := range object.Status.Endpoints {
				object.Resolve(nil, endpoint.Group)
			}
		}
		object.SetConfigured(err)
		if complete {
			object.Status.Endpoints = slices.DeleteFunc(object.Status.Endpoints, func(endpoint skupperv2alpha1.Endpoint) bool {
				return !slices.Contains(d.Groups, endpoint.Group)
			})
		}
		for _, group := range d.Groups {
			if !complete {
				break
			}
			var resolved []skupperv2alpha1.Endpoint
			for _, access := range s.Accesses {
				name := object.Name
				if group != "skupper-router" {
					name += "-2"
				}
				if accessErr == nil && access.Name == name && reflect.DeepEqual(access.OwnerReferences, routerAccessOwner(object)) {
					resolved = append(resolved, access.Status.Endpoints...)
				}
			}
			object.Resolve(resolved, group)
		}
		if complete && len(d.Groups) == 0 {
			object.Resolve(nil, "")
		}
		slices.SortFunc(object.Status.Endpoints, compareEndpoint)
		endpoints = append(endpoints, object.Status.Endpoints...)
		write("RouterAccess", observed, object)
	}
	slices.SortFunc(endpoints, compareEndpoint)
	for _, observed := range s.Sites {
		if observed.DeletionTimestamp != nil {
			continue
		}
		object := observed.DeepCopy()
		object.Status.Controller = &m.Controller
		if d.Site == nil || object.UID != d.Site.UID {
			err := aggregateErr
			if d.Site != nil {
				err = errors.Join(err, fmt.Errorf("An active site already exists in the namespace (%s)", d.Site.Name))
			} else if err == nil {
				err = fmt.Errorf("No active site in namespace")
			}
			object.SetConfigured(err)
		} else if !complete {
			object.SetConfigured(aggregateErr)
		} else {
			object.Status.DefaultIssuer = object.DefaultIssuer()
			object.SetConfigured(errors.Join(aggregateErr, d.LinkAccessError))
			object.Status.Network = d.Network
			object.Status.SitesInNetwork = len(d.Network)
			object.SetEndpoints(endpoints)
			state := skupperv2alpha1.PendingCondition("No router pod is ready")
			pods := slices.Clone(d.RouterPods)
			slices.SortFunc(pods, func(a, b *corev1.Pod) int { return compareDefinition(a, b) })
			for _, pod := range pods {
				if pod.DeletionTimestamp != nil {
					continue
				}
				if isPodRunning(pod) && isPodReady(pod) {
					state = skupperv2alpha1.ReadyCondition()
					break
				}
				state = podState(pod)
			}
			// Preserve the initial "Not Running" aggregate until a Pod has
			// actually been observed. Once Running exists, an empty inventory
			// must withdraw prior readiness (including deletion of the last Pod).
			if len(pods) != 0 || meta.FindStatusCondition(object.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_RUNNING) != nil {
				object.SetRunning(state)
			}
			object.RefreshAggregatedStatus()
		}
		write("Site", observed, object)
	}
	if complete && d.Site == nil {
		for _, observed := range s.Tokens {
			if !observed.IsRedeemed() {
				continue
			}
			object := observed.DeepCopy()
			object.SetRedeemedWithSiteDeletion()
			write("AccessToken", observed, object)
		}
	}
	return results, statusErr
}

func firstError(failures ...error) error {
	for _, err := range failures {
		if err != nil {
			return err
		}
	}
	return nil
}

func setMatchingPending(status *skupperv2alpha1.Status, generation int64, message string) {
	state := skupperv2alpha1.PendingCondition(message)
	status.SetCondition(skupperv2alpha1.CONDITION_TYPE_MATCHED, state, generation)
	if configured := meta.FindStatusCondition(status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED); configured != nil && configured.Status == metav1.ConditionFalse {
		state = skupperv2alpha1.ConditionState{Status: configured.Status, Reason: skupperv2alpha1.StatusType(configured.Reason), Message: configured.Message}
	}
	status.SetCondition(skupperv2alpha1.CONDITION_TYPE_READY, state, generation)
	status.StatusType, status.Message = state.Reason, state.Message
}

// siteStatus borrows typed status and conditions without copying spec or metadata.
// The caller owns these detached objects and must not mutate the returned values.
func siteStatus(object runtime.Object) (any, []metav1.Condition, error) {
	switch o := object.(type) {
	case *skupperv2alpha1.Site:
		return &o.Status, o.Status.Conditions, nil
	case *skupperv2alpha1.Listener:
		return &o.Status, o.Status.Conditions, nil
	case *skupperv2alpha1.MultiKeyListener:
		return &o.Status, o.Status.Conditions, nil
	case *skupperv2alpha1.Connector:
		return &o.Status, o.Status.Conditions, nil
	case *skupperv2alpha1.AttachedConnector:
		return &o.Status, o.Status.Conditions, nil
	case *skupperv2alpha1.AttachedConnectorBinding:
		return &o.Status, o.Status.Conditions, nil
	case *skupperv2alpha1.Link:
		return &o.Status, o.Status.Conditions, nil
	case *skupperv2alpha1.RouterAccess:
		return &o.Status, o.Status.Conditions, nil
	case *skupperv2alpha1.AccessToken:
		return &o.Status, o.Status.Conditions, nil
	default:
		return nil, nil, fmt.Errorf("unsupported Site status object %T", object)
	}
}

func siteStatusesEqual(before, after any) (bool, error) {
	if reflect.DeepEqual(before, after) {
		return true, nil
	}
	// Preserve wire equality when Go values differ: omitempty collapses empty
	// slices/maps, while non-optional fields distinguish nil from empty. Time
	// serialization may also discard subsecond precision. Only project status,
	// never the (often much larger) spec and metadata.
	previous, err := runtime.DefaultUnstructuredConverter.ToUnstructured(before)
	if err != nil {
		return false, err
	}
	current, err := runtime.DefaultUnstructuredConverter.ToUnstructured(after)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(previous, current), nil
}

func compareEndpoint(a, b skupperv2alpha1.Endpoint) int {
	return slices.Compare([]string{a.Group, a.Name, a.Host, a.Port}, []string{b.Group, b.Name, b.Host, b.Port})
}

func (m *Scope) writeStatus(ctx context.Context, object runtime.Object) (runtime.Object, error) {
	client := m.Clients.GetSkupperClient().SkupperV2alpha1()
	options := metav1.UpdateOptions{}
	switch o := object.(type) {
	case *skupperv2alpha1.Site:
		return client.Sites(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.Listener:
		return client.Listeners(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.MultiKeyListener:
		return client.MultiKeyListeners(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.Connector:
		return client.Connectors(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.AttachedConnector:
		return client.AttachedConnectors(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.AttachedConnectorBinding:
		return client.AttachedConnectorBindings(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.Link:
		return client.Links(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.RouterAccess:
		return client.RouterAccesses(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.AccessToken:
		return client.AccessTokens(o.Namespace).UpdateStatus(ctx, o, options)
	default:
		return nil, fmt.Errorf("unsupported Site status object %T", object)
	}
}
