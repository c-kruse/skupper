package site

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/resource"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Scope reconciles one namespace at a time.
type Scope struct {
	Caches       *ScopeCaches
	Clients      internalclient.Clients
	ConfigWriter kubeqdr.ConfigMapWriter
	Parameters   func(string) SnapshotParameters
	Controlled   func(string) bool
	Stop         <-chan struct{}
	Controller   skupperv2alpha1.Controller
	applyCache   *resource.SSASuccessCache
}

func (m *Scope) Kind() string { return "SiteScope" }
func (m *Scope) Describe(event watchers.ResourceChange) string {
	return m.Kind() + " " + event.Key
}

// ObserveSite returns a copy of the active Site from cached observations.
func (m *Scope) ObserveSite(namespace string) (*skupperv2alpha1.Site, error) {
	if m.Controlled != nil && !m.Controlled(namespace) {
		return nil, nil
	}
	if err := m.allowWrite(namespace); err != nil {
		return nil, err
	}
	snapshot, err := m.Caches.siteIdentity(namespace)
	if err != nil {
		return nil, err
	}
	snapshot.Controlled = true
	return snapshot.ActiveSite()
}

func (m *Scope) Handle(event watchers.ResourceChange) (err error) {
	phase := "key"
	var results []siteActionResult
	defer func() { m.logResults(event.Key, phase, results, err) }()
	if event.Key == "" || strings.Contains(event.Key, "/") {
		return fmt.Errorf("Site scope requires a namespace key")
	}
	if m.Controlled != nil && !m.Controlled(event.Key) {
		return nil
	}
	if err := m.allowWrite(event.Key); err != nil {
		return err
	}
	if m.applyCache == nil {
		// Allow 1,024 HA Sites with 1,024 exposure Services and six infrastructure outputs each.
		m.applyCache = resource.NewSSASuccessCache(1024*1030, "skupper-controller")
	}
	phase = "snapshot"
	parameters := m.Parameters(event.Key)
	parameters.Controlled = true
	snapshot, err := m.Caches.Snapshot(event.Key, parameters)
	if err != nil {
		return err
	}
	phase = "plan"
	desired, inputErr := Derive(snapshot)
	if desired.NetworkError != nil {
		slog.Warn("Could not read network status", "component", "kube.site.scope", "scope", "Site", "key", event.Key, "error", desired.NetworkError)
	}
	if desired.SizingError != nil {
		slog.Warn("Could not apply all Site sizing settings", "component", "kube.site.scope", "scope", "Site", "key", event.Key, "error", desired.SizingError)
	}
	derivationComplete := inputErr == nil
	var plan sitePlan
	if derivationComplete {
		plan = planSite(snapshot, desired, m.ConfigWriter, m.applyCache)
	}
	phase = "execute"
	results, executionErr := m.execute(context.Background(), plan)
	err = errors.Join(inputErr, executionErr)
	if requiresFreshSnapshot(results) {
		return err
	}
	statusInputErr := inputErr
	if plan.requiresRecreation() {
		// Immutable-selector migration deliberately stops the entire pass until
		// fresh observations arrive, rather than failing an independent output.
		statusInputErr = errors.Join(statusInputErr, executionErr)
	}
	statusResults, statusErr := m.updateStatuses(context.Background(), snapshot, desired, statusInputErr, derivationComplete, results)
	results = append(results, statusResults...)
	// A successful failure-status write never swallows the original retry error.
	return errors.Join(err, statusErr)
}

// A rejected stale plan cannot establish status. SSA ownership conflicts still
// report failure; other conflicts require retrying from fresh observations.
func requiresFreshSnapshot(results []siteActionResult) bool {
	for _, result := range results {
		if apierrors.IsAlreadyExists(result.err) ||
			(apierrors.IsConflict(result.err) && !apierrors.HasStatusCause(result.err, metav1.CauseTypeFieldManagerConflict)) {
			return true
		}
	}
	return false
}

func (m *Scope) logResults(key, phase string, results []siteActionResult, err error) {
	logger := slog.Default().With("component", "kube.site.scope", "scope", "Site", "key", key)
	failed, unchanged := 0, 0
	for _, result := range results {
		level := slog.LevelInfo
		if result.outcome == "unchanged" {
			level = slog.LevelDebug
			unchanged++
		} else if result.err != nil {
			level = slog.LevelError
			failed++
		}
		action := result.action
		if action == "" {
			action = "ensure"
		}
		attributes := []any{"kind", result.kind, "namespace", result.namespace, "name", result.name,
			"action", action, "outcome", result.outcome, "duration", result.duration}
		if result.err != nil {
			attributes = append(attributes, "error", result.err)
		} else if action == "status" {
			conditions := make([]map[string]any, 0, len(result.conditions))
			for _, condition := range result.conditions {
				conditions = append(conditions, map[string]any{"type": condition.Type, "status": condition.Status,
					"reason": condition.Reason, "message": condition.Message, "observed_generation": condition.ObservedGeneration})
			}
			attributes = append(attributes, "conditions", conditions)
		}
		logger.Log(context.Background(), level, "Site scope action", attributes...)
	}
	outcome := "succeeded"
	if err != nil {
		outcome = "failed"
	}
	logger.Debug("Reconciled Site scope", "phase", phase, "actions", len(results), "failed_actions", failed,
		"unchanged_actions", unchanged, "outcome", outcome, "error", err)
}
