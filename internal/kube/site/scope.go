package site

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/skupperproject/skupper/internal/kube/resource"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (m *Scope) Kind() string { return "SiteScope" }
func (m *Scope) Describe(event watchers.ResourceChange) string {
	return m.Kind() + " " + event.Key
}

// ObserveSite is the nonconstructing read boundary for Grant/token commands,
// including concurrent HTTP requests. It reads informer observations and stable
// lifetime/control inputs only, never queue-owned policy or runtime maps. The
// returned Site is detached; invoking this method cannot instantiate a writer.
func (m *Scope) ObserveSite(namespace string) (*skupperv2alpha1.Site, error) {
	if m.Controlled != nil && !m.Controlled(namespace) {
		return nil, nil
	}
	if err := m.allowWrite(namespace); err != nil {
		return nil, err
	}
	snapshot, err := m.Caches.Snapshot(namespace, SnapshotParameters{Controlled: true})
	if err != nil {
		return nil, err
	}
	return snapshot.ActiveSite()
}

// Handle is one namespace-wide writer. It has no special startup recovery path
// and does not retain definitions, allocation maps or previous action results.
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
		// One bounded cache per controller, not one per namespace. Enough
		// receipts for thousands of native outputs; eviction only reapplies.
		m.applyCache = resource.NewSSASuccessCache(16384, "skupper-controller")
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
	complete := inputErr == nil
	var plan sitePlan
	if inputErr == nil {
		plan = planSite(snapshot, desired, m.ConfigWriter, m.applyCache)
	}
	phase = "execute"
	results, executionErr := m.execute(context.Background(), plan)
	err = errors.Join(inputErr, executionErr)
	for _, result := range results {
		if apierrors.IsAlreadyExists(result.err) ||
			(apierrors.IsConflict(result.err) && !apierrors.HasStatusCause(result.err, metav1.CauseTypeFieldManagerConflict)) {
			// A rejected stale plan cannot establish status. Keep prior conditions
			// and retry from fresh observations; SSA ownership conflicts still fail.
			return err
		}
	}
	statusInputErr := inputErr
	if len(plan.recreateNative) != 0 {
		// Immutable-selector migration deliberately stops the entire pass until
		// fresh observations arrive, rather than failing an independent output.
		statusInputErr = errors.Join(statusInputErr, executionErr)
	}
	statusResults, statusErr := m.updateStatuses(context.Background(), snapshot, desired, statusInputErr, complete, results)
	results = append(results, statusResults...)
	// A successful failure-status write never swallows the original retry error.
	return errors.Join(err, statusErr)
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
