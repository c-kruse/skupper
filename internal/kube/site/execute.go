package site

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/skupperproject/skupper/internal/kube/site/resources"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type siteActionResult struct {
	kind, namespace, name, action string
	outcome                       string
	duration                      time.Duration
	status                        *skupperv2alpha1.Status
	healthChanged                 bool
	err                           error
}

type executionOutcome struct {
	results        []siteActionResult
	err            error
	publicationErr error
	serviceErrors  map[string]error
	accessErrors   map[string]error
}

// Check lifetime and namespace control before each write.
func (m *Scope) allowWrite(namespace string) error {
	if m.Stop == nil {
		return fmt.Errorf("Site scope lifetime unavailable")
	}
	select {
	case <-m.Stop:
		return fmt.Errorf("Site scope retired")
	default:
	}
	if m.Controlled == nil || !m.Controlled(namespace) {
		return fmt.Errorf("Site scope namespace is not controlled")
	}
	return nil
}

func observedIdentity(object metav1.Object) error {
	if object.GetUID() == "" || object.GetResourceVersion() == "" {
		return fmt.Errorf("guarded Site operation requires observed UID and resourceVersion")
	}
	return nil
}

// execute persists TLS revisions before publishing configs and rolling Deployments.
func (m *Scope) execute(ctx context.Context, p sitePlan) (outcome executionOutcome) {
	e := siteExecution{
		executionOutcome: executionOutcome{serviceErrors: map[string]error{}, accessErrors: map[string]error{}},
		scope:            m, ctx: ctx, plan: p, blockedGroup: map[string]error{},
	}
	defer func() {
		e.cleanup()
		outcome = e.executionOutcome
	}()
	if err := e.recreateIncompatibleResources(); err != nil {
		e.publicationErr = firstError(e.publicationErr, err)
		return
	}
	for _, failure := range p.failures {
		e.results = append(e.results, failure)
		e.err = errors.Join(e.err, failure.err)
		switch failure.kind {
		case "Certificate":
			e.failPrerequisite(failure.err)
		case "RouterAccess":
			e.accessErrors[failure.name] = errors.Join(e.accessErrors[failure.name], failure.err)
		case "ConfigMap":
			e.blockGroup(failure.name, failure.err)
		}
	}
	e.applyTLSSecrets()
	e.applyCertificates()
	defaultAccessUID := e.applyRouterAccess()
	e.applySecuredAccess(defaultAccessUID)
	e.applyNativeResources()
	e.publishRouterConfigs()
	e.applyDeployments()
	return
}

// siteExecution tracks outcomes and publication dependencies for one pass only.
type siteExecution struct {
	executionOutcome
	scope        *Scope
	ctx          context.Context
	plan         sitePlan
	prereqErr    error
	blockedGroup map[string]error
}

func (e *siteExecution) failPrerequisite(err error) {
	e.prereqErr = errors.Join(e.prereqErr, err)
	e.publicationErr = firstError(e.publicationErr, err)
}

func (e *siteExecution) blockGroup(group string, err error) {
	e.blockedGroup[group] = errors.Join(e.blockedGroup[group], err)
	e.publicationErr = firstError(e.publicationErr, err)
}

func (e *siteExecution) recordBlocked(kind string, object metav1.Object, err error) {
	e.results = append(e.results, siteActionResult{kind: kind, namespace: object.GetNamespace(), name: object.GetName(), action: "blocked", outcome: "failed", err: err})
}

func (e *siteExecution) run(kind, action string, object metav1.Object, operation func() error) error {
	started := time.Now()
	result := siteActionResult{kind: kind, action: action, namespace: object.GetNamespace(), name: object.GetName(), outcome: "succeeded"}
	result.err = e.scope.allowWrite(result.namespace)
	if result.err == nil {
		result.err = operation()
	}
	if result.err != nil {
		result.outcome = "failed"
		e.err = errors.Join(e.err, result.err)
	}
	result.duration = time.Since(started)
	e.results = append(e.results, result)
	return result.err
}

func (e *siteExecution) write(kind string, object metav1.Object, operation func(update bool) error) error {
	action := "create"
	if object.GetUID() != "" {
		action = "update"
	}
	return e.run(kind, action, object, func() error {
		if action == "update" {
			if err := observedIdentity(object); err != nil {
				return err
			}
		}
		return operation(action == "update")
	})
}

func (e *siteExecution) recreateIncompatibleResources() error {
	m, ctx, p := e.scope, e.ctx, e.plan
	for _, object := range p.recreateNative {
		if err := e.run(object.GetKind(), "delete", object, func() error {
			if err := observedIdentity(object); err != nil {
				return err
			}
			uid, rv := object.GetUID(), object.GetResourceVersion()
			background := metav1.DeletePropagationBackground
			err := m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Delete(ctx, object.GetName(), metav1.DeleteOptions{
				Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}, PropagationPolicy: &background,
			})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}); err != nil {
			return err
		}
	}
	if len(p.recreateNative) != 0 {
		err := fmt.Errorf("router Deployment selector migration awaiting fresh observation")
		e.err = errors.Join(e.err, err)
		return err
	}
	return nil
}

func (e *siteExecution) applyTLSSecrets() {
	m, ctx, p := e.scope, e.ctx, e.plan
	for _, secret := range p.tlsSecrets {
		if err := e.run("Secret", "update", secret, func() error {
			if err := observedIdentity(secret); err != nil {
				return err
			}
			_, err := m.Clients.GetKubeClient().CoreV1().Secrets(secret.Namespace).Update(ctx, secret.DeepCopy(), metav1.UpdateOptions{})
			return err
		}); err != nil {
			e.failPrerequisite(err)
		}
	}
}

func (e *siteExecution) applyCertificates() {
	m, ctx, p := e.scope, e.ctx, e.plan
	for _, certificate := range p.certificates {
		if err := e.write("Certificate", certificate, func(update bool) error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().Certificates(certificate.Namespace)
			if update {
				_, err := client.Update(ctx, certificate, metav1.UpdateOptions{})
				return err
			}
			_, err := client.Create(ctx, certificate, metav1.CreateOptions{})
			return err
		}); err != nil {
			e.failPrerequisite(err)
		}
	}
}

func (e *siteExecution) applyRouterAccess() types.UID {
	m, ctx, p := e.scope, e.ctx, e.plan
	var defaultAccessUID types.UID
	if access := p.routerAccess; access != nil {
		if err := e.write("RouterAccess", access, func(update bool) error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().RouterAccesses(access.Namespace)
			var written *skupperv2alpha1.RouterAccess
			var err error
			if update {
				written, err = client.Update(ctx, access.DeepCopy(), metav1.UpdateOptions{})
			} else {
				written, err = client.Create(ctx, access.DeepCopy(), metav1.CreateOptions{})
			}
			if err == nil {
				defaultAccessUID = written.UID
			}
			return err
		}); err != nil {
			e.accessErrors[access.Name] = errors.Join(e.accessErrors[access.Name], err)
		}
	}
	return defaultAccessUID
}

func (e *siteExecution) applySecuredAccess(defaultAccessUID types.UID) {
	m, ctx, p := e.scope, e.ctx, e.plan
	for _, intent := range p.accesses {
		access := intent.DeepCopy()
		if defaultAccessUID != "" && p.desired.DefaultAccess != nil {
			for i, ref := range access.OwnerReferences {
				if ref.Kind == "RouterAccess" && ref.Name == p.desired.DefaultAccess.Name && ref.UID == "" {
					access.OwnerReferences[i].UID = defaultAccessUID
				}
			}
		}
		if len(access.OwnerReferences) == 1 && access.OwnerReferences[0].UID == "" {
			continue
		}
		if err := e.write("SecuredAccess", access, func(update bool) error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().SecuredAccesses(access.Namespace)
			if update {
				_, err := client.Update(ctx, access, metav1.UpdateOptions{})
				return err
			}
			_, err := client.Create(ctx, access, metav1.CreateOptions{})
			return err
		}); err != nil {
			owner := access.OwnerReferences[0].Name
			e.accessErrors[owner] = errors.Join(e.accessErrors[owner], err)
		}
	}
}

func (e *siteExecution) applyNative(operation nativeOperation) error {
	m, ctx := e.scope, e.ctx
	object := operation.desired
	if operation.err != nil {
		return e.run(object.GetKind(), "plan", object, func() error { return operation.err })
	}
	if !operation.required {
		e.results = append(e.results, siteActionResult{kind: object.GetKind(), namespace: object.GetNamespace(), name: object.GetName(), action: "update", outcome: "unchanged"})
		return nil
	}
	if len(operation.handoff) != 0 {
		if err := e.run(object.GetKind(), "update", object, func() error {
			written, err := m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Patch(ctx, object.GetName(), types.JSONPatchType, operation.handoff, metav1.PatchOptions{})
			if err == nil {
				operation.observed = written
			}
			return err
		}); err != nil {
			return err
		}
	}
	action := "create"
	if operation.observed != nil {
		action = "update"
	}
	unchanged := false
	if err := e.run(object.GetKind(), action, object, func() error {
		written, err := resources.ApplyNative(ctx, m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()), operation.observed, object, "skupper-controller")
		if err == nil && operation.observed != nil {
			err = m.applyCache.Remember(written, object)
		}
		unchanged = err == nil && operation.observed != nil && written.GetResourceVersion() == operation.observed.GetResourceVersion()
		return err
	}); err != nil {
		return err
	}
	if unchanged {
		e.results[len(e.results)-1].outcome = "unchanged"
	}
	return nil
}

func (e *siteExecution) applyNativeResources() {
	for _, operation := range e.plan.native {
		kind, name := operation.desired.GetKind(), operation.desired.GetName()
		if kind != "Deployment" {
			if err := e.applyNative(operation); err != nil && kind == "Service" {
				e.serviceErrors[name] = errors.Join(e.serviceErrors[name], err)
			}
		} else if operation.err != nil {
			if err := e.applyNative(operation); err != nil {
				e.blockGroup(name, err)
			}
		}
	}
}

func (e *siteExecution) publishRouterConfigs() {
	m, ctx := e.scope, e.ctx
	for _, cm := range e.plan.configMaps {
		if reason := errors.Join(e.prereqErr, e.blockedGroup[cm.Name]); reason != nil {
			e.recordBlocked("ConfigMap", cm, reason)
			continue
		}
		if err := e.write("ConfigMap", cm, func(update bool) error {
			client := m.Clients.GetKubeClient().CoreV1().ConfigMaps(cm.Namespace)
			if update {
				_, err := client.Update(ctx, cm.DeepCopy(), metav1.UpdateOptions{})
				return err
			}
			_, err := client.Create(ctx, cm.DeepCopy(), metav1.CreateOptions{})
			return err
		}); err != nil {
			e.blockGroup(cm.Name, err)
		}
	}
}

func (e *siteExecution) applyDeployments() {
	// Publish configuration before changing the digest that rolls its router.
	// A failed publication must leave the old Deployment intact for retry.
	for _, operation := range e.plan.native {
		if operation.desired.GetKind() != "Deployment" || operation.err != nil {
			continue
		}
		if reason := errors.Join(e.prereqErr, e.blockedGroup[operation.desired.GetName()]); reason != nil {
			e.recordBlocked("Deployment", operation.desired, reason)
			continue
		}
		e.applyNative(operation)
	}
}

// cleanup attempts each deletion even when other operations fail.
func (e *siteExecution) cleanup() {
	m, ctx, p := e.scope, e.ctx, e.plan
	remove := func(kind string, object metav1.Object, operation func(metav1.DeleteOptions) error) error {
		missing := false
		err := e.run(kind, "delete", object, func() error {
			if err := observedIdentity(object); err != nil {
				return err
			}
			uid, rv := object.GetUID(), object.GetResourceVersion()
			err := operation(metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
			if apierrors.IsNotFound(err) {
				missing = true
				return nil
			}
			return err
		})
		if missing {
			e.results[len(e.results)-1].outcome = "unchanged"
		}
		return err
	}
	for _, object := range p.deleteNative {
		remove(object.GetKind(), object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Delete(ctx, object.GetName(), options)
		})
	}
	for _, object := range p.deleteServices {
		remove("Service", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetKubeClient().CoreV1().Services(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	for _, object := range p.deleteConfigMaps {
		remove("ConfigMap", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetKubeClient().CoreV1().ConfigMaps(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	for _, object := range p.deleteAccesses {
		if err := remove("SecuredAccess", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetSkupperClient().SkupperV2alpha1().SecuredAccesses(object.Namespace).Delete(ctx, object.Name, options)
		}); err != nil {
			owner := object.OwnerReferences[0].Name
			e.accessErrors[owner] = errors.Join(e.accessErrors[owner], err)
		}
	}
}
