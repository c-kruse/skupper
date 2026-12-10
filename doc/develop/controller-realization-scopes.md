# Controller realization scopes

A realization scope is a grouping of output resources and fields owned by the
skupper controller and the input resources that must be considered together in
order to produce those outputs. The principal scope, the Site scope, encloses
everything pertaining to the operation of an individual Site namespace: the
router deployment and configuration, endpoint types, listener services, and all
inputs required to produce it.

**Status: In Progress.** This document describes realization scopes as intended. An incremental
migration is tracked in #2616.

## The Skupper Controller High Level Description

The skupper controller uses familiar kubernetes controller types and patterns
in order to do work. It DOES NOT use the popular controller runtime packages,
but instead uses the primitives in client-go.

When the controller starts, it registers a collection of Informers that
register watchers with the kubernetes API for collections of resources,
synchronizes a local cache of those resources, keeps them in sync and, fires
callbacks for change events. When the controller gets a callback for one of
these resource events it enqueues a work item (key, handler) in a deduplicating
work queue. A single worker runs on a loop pulling and handling work items
sequentially.

### Resource Scope Routing

Resource event handlers perform minimal work. They evaluate the resource that
changed to determine which scope(s) it may effect. For example, a Link in
namespace "east" concerns the Site scope for namespace "east". Relevant scopes
are then queued with their handler, and the resource handler returns.

Static registration and Certificate/SecuredAccess dependency routing live in
`internal/kube/controller/routing.go`, entered through `registerRouting`.
Informer intake queues a resource handler and namespace/name key; that handler
reads the **current cache**, including nil after deletion, and enqueues stable
scope handlers on the same serial EventProcessor. Domain packages own snapshots,
derivation, plans, execution and authorization; they do not register these
scopes' watches or route invalidations. Namespace-indexed inventories propagate
lookup errors rather than treating unavailable observations as empty state.

The Site namespace handler is the only registered Site writer, including Access
endpoint propagation to RouterAccess. Initial realization uses the same handler
as later reconciliation. Native watches are field-selected to `skupper-router`
(and `skupper-router-2` for Deployments), preserving foreign same-name blockers
without depending on labels. Durable native identity anchors are restricted to
these actual infrastructure names; arbitrary-name Site-owned native objects are
not identity anchors. Site ConfigMaps use three disjoint exact-name watches
(`skupper-router`, `skupper-router-2`, `skupper-network-status`) plus a disjoint
router-config-marker watch for other names. Shared Service/Secret discovery and
other ConfigMap consumers retain their separate observation contracts.

Pod observation demand is reconstructed from live controlled Sites, Connector
selectors and authorized AttachedConnector bindings, including source namespaces
without a Site. Identical normalized namespace/selector subscriptions are shared;
empty matching collections remain subscribed. The controller starts, synchronizes
and retires these observations on the serial processor. Initial subscriptions
join a second startup synchronization barrier. Later synchronization completes
asynchronously and explicitly wakes consumers, including empty lists. A snapshot
requires synchronized collections for its exact detached definitions, never
interpreting an unavailable collection as no backends. Each selector retains its
own observations so overlapping streams cannot erase each other's membership.
Pod spec and managedFields are stripped before cache storage; metadata and full
status remain for selection, ordering and diagnostics. Callbacks only enqueue
scope work, never write routing. Shutdown stops subscriptions;
retired callbacks cannot affect a replacement subscription's state. Grant HTTP commands retain their existing semantics
and watches, but read a detached active Site without constructing a Site writer.
Optional provider APIs are registered at setup and require restart after
installation. An unavailable cache is not an empty synchronized inventory.

Host Connector health checks belong to the kube-adaptor. Site publishes complete
host connector intent and does not probe remote hosts or gate Configured on their
reachability. The adaptor filters the running router's bridge configuration.

Access routing explicitly includes the notified key when its definition is
absent and discovers old Certificate targets and missing owners from unfiltered
surviving outputs. After five queue requeues, recovery needs another notification,
a surviving input/output resync, or restart inventory; deleted definitions do
not resync. Only startup and the named controller-namespace `skupper` Gateway
watch wake the singleton Gateway writer. Equal-resourceVersion notifications
remain enabled for time-based renewal and eventual policy/control propagation.
Site control changes additionally wake current Sites and surviving Site outputs:
still-controlled targets must withdraw cross-namespace attachments when source
control is lost. Site execution rechecks current-cache control at each write,
including source-namespace status writes. Access policy/control fanout remains
deferred; this does not broaden its routing contract.

### Scope Handlers

Scope handlers follow a structure meant to reduce potential for side effects,
aide in testability, and minimize API resource utilization.

* **Snapshot** the synchronized informer caches and copy all observed inputs
  and outputs.
* **Derive** the desired state of output resources and fields from the frozen
  snapshot.
* **Plan** a minimal set of mutations to realize the desired state.
* **Execute** performs API operations, credential generation, runtime
  configuration changes, etc.
* **Log** actions attempted and their outcomes.

## Site Scope

**Key:** namespace. Only one active Site per namespace.

**Inputs:** All Site resources in the namespace, Listener, MultiKeyListener,
Connector, Link, RouterAccess, AttachedConnectorBindings and eligible
AttachedConnectors, Connector targeted selector Pods, router Pods, the
skupper-network-status ConfigMap, TLS and proxy Secrets, router configuration
ConfigMaps (for port allocation), router Deployments, Services and RBAC, Certificate
and SecuredAccess, sizing, metadata, AccessTokens.

**Outputs:** router Deployments with Pod template, router configuration
ConfigMaps, generated ServiceAccount, Role and RoleBindings when Site does not
specify a ServiceAccount. Local router and listener Services. Site
Certificates. RouterAccess when Site is configured with linkAccess.Site,
SecuredAccess, endpoint/Link/RouterAccess status. Annotations of certain
tlsCredentials Secrets.

**Preserves** existing active Site, service port mappings, ssl profile ordinals
and oldest-valid ordinal.

Active Site identity comes from exclusively Site-owned surviving infrastructure,
anchored first by the primary router ConfigMap. Without an ownership anchor,
creation timestamp, namespace/name and UID provide deterministic selection. A
same-name replacement never adopts old-UID or foreign outputs. Failed derivation
never substitutes an empty desired state for cleanup. Without a live active Site,
owner-gone infrastructure is left to Kubernetes garbage collection. SecuredAccess
cleanup requires its exact RouterAccess author to be observed; cache absence does
not prove author deletion. An unobserved default author's placeholder UID defers
its existing exposure instead of adopting, deleting or replacing it. Obsolete HA
outputs and Listener Services still retire from complete desired inventory,
including host changes and disappearing per-target destinations. Unrelated binding
errors do not gate this cleanup or become Site/handler errors. Listener Service
metadata can be repaired only with exclusive current-Site API/name/UID ownership.
Deletion additionally requires the specific output markers and observed
UID/resourceVersion preconditions. Marker loss can deliberately retain
an obsolete output rather than authorize unsafe deletion.

Listener and MultiKeyListener share Service-port arbitration. A published claim
on an exclusively current-Site-owned Service wins over newcomers of either kind
while its definition still requests that host and port, including per-target
Services. TLS errors do not release the claim. Host/port changes, deletion and
disappearing per-target destinations release it; a former winner cannot displace
a new incumbent. Without an incumbent, existing deterministic ordering remains.
An occupied per-target port reports a Listener error without withdrawing its
base or other non-conflicting targets. Foreign/reserved Service refusals remain.
Each authored port records its kind/name in the reserved Service annotation
`internal.skupper.io/listener-claim-<port>`, after metadata templates. Obsolete
claim annotations are removed. Legacy Services backfill from their port name
and primary router target; surviving router configuration is a fallback when the
Service is absent. If both kinds have the same encoded legacy port name and no
explicit claim or primary router target survives, the old claimant cannot be
recovered and deterministic ordering resolves that ambiguity.

Planning refusals are output-local and all API errors still reach retries even
when failure statuses are written. Access authoring failures do not stop native
infrastructure or router configuration. Certificate/TLS persistence failures still
block dependent configuration publication. Binding Configured reports its own first
broken dependency; unrelated Access errors remain on Site and the relevant Access.
A user-owned default-name RouterAccess is ordinary input, not overwritten; Site
reports that its default access was not authored. RouterAccess reports missing TLS
credentials on itself without turning that ordinary input condition into a Site error.
On an edge Site, every RouterAccess is rejected: Configured is False/Error,
no router listeners or SecuredAccess are realized, and prior owned exposure and
endpoints are withdrawn. Existing definitions are retained for correction or a
Site mode change. Edge Sites do not author default incoming RouterAccess; an
explicit spec.linkAccess request sets Site Configured to False/Error without
blocking unrelated realization or causing retries. Empty/none linkAccess remains
valid. Outgoing Links still select edge-role connectors. Interior Sites retain
both default roles. RouterAccess validation is resource-local, not a retryable
Site failure.

Malformed network status retains Site's last confirmed network inventory for
per-target realization and does not prevent ordinary routing. Listener and Connector
Matched/Ready are Pending without a ready router or readable network status, so stale
membership cannot claim readiness. MultiKeyListener and AttachedConnectorBinding keep
their existing matching gates. Port recovery, native ownership, legacy selector
migration and readable router-config carry-forward semantics are unchanged.
Incomplete derivation preserves the previous matching conditions rather than
inferring router readiness from partial observations. Malformed network status is
logged even without a ready router. Unreadable router configuration and TLS
revision derivation failures still fail closed; configuration rebuild and routing
fragment recovery are not implemented.

### Site Certificate definitions

Site plans its three infrastructure Certificate definitions from the synchronized
Certificate inventory, then executes only changed typed creates or UID/RV-guarded
updates. The retired incremental Site writer and its Pod callbacks, startup
recovery, Certificate/Access Ensure APIs and Certificate write-through acknowledgment cache
are removed with this cutover. Each existing output must have exactly
one owner identifying the current Site API/name/UID; unowned, foreign, co-owned,
old-UID and Access-aggregate-marked objects are conflicts, not adoption candidates.
A deleting Certificate blocks realization until a fresh observation permits it.
This deliberately tightens the old Ensure acceptance of controlled co-owned objects.

Planning preserves status and unrelated metadata, evaluates captured metadata
policy, and maintains the controlled marker and the active Site's hosts annotation
used by Certificate realization. Policy cannot delegate these outputs to the
Access aggregate. Missing protocol markers can be repaired only after exclusive
ownership is established. Equal host sets retain their observed representation;
only final metadata/spec differences authorize a write. An AlreadyExists or
update conflict is returned for ordinary retry and fresh informer observation,
not resolved by an executor live read. Restart reconstructs unfinished writes
from durable objects. The Certificate scope still owns Secret issuance/status;
SecuredAccess's separate Certificate aggregate and shared-host rules are unchanged.

### Native SSA success cache

Deployment, Service, ServiceAccount, Role and RoleBinding intent contains only
Site-authored fields. A controller-local, 16,384-entry instance of the shared
`resource.SSASuccessCache` remembers successful nonforcing main-resource apply
requests (SecuredAccess uses a separate 1,024-entry instance). Each receipt contains GVK, namespace,
name, UID, the **successful response's resourceVersion**, field manager and a
SHA-256 digest of the original authored JSON payload, before execution adds
UID/RV guards. It stores no resource objects. Only successful real SSA records a
receipt: POST, ownership handoff, failed/uncertain writes and dry runs do not.

A hit means **this request already succeeded at this observed revision**, not
that authored values literally equal the admitted object. Admission may rewrite
an authored value; a successful response still establishes a receipt. Changed
intent (including ownership-only acquisition/release or owned-field omission),
manager, UID or observed RV causes an apply. Even unrelated/status-only RV
changes miss. JSON map-key order is immaterial; list order remains significant.
There is no local observed-schema/defaulting/managed-fields comparison and no
server-version gate on lookup. The compiled native schema is still used for
POST provenance and the existing ownership handoff, not on settled cache hits.

Cache loss, eviction and restart cause server reevaluation, not lost desired
state or a special recovery path. The cache is scoped to one cluster and fixed
apply policy. It has no TTL or periodic admission-refresh guarantee; admission
policy changes without an object revision are not observed. An old receipt can
match a stale informer observation until the watch catches up, not a linearizable
read. Missing resources use POST, not `resourceVersion=0`, which is not a native
create-only guard. Existing applies carry observed UID and resourceVersion, and
ownership/control checks precede lookup and every write. Gateway/TLSRoute keep
the Access contract: the shared Gateway's authority is its reserved location,
observed authorized writes force-correct with an RV guard, and unseen writes are
nonforcing. Site native resources do not inherit that force/adoption policy.

POST and the previous typed Site writer leave Update ownership, which can
conflict even with an Apply manager of the same name. After proving exclusive
current-Site ownership, planning prepares a UID/RV-guarded metadata-only handoff
for the `skupper-controller` and legacy `controller` Update entries. New POSTs
persist the original authored field set in the temporary
`internal.skupper.io/native-initial-fields` annotation. Handoff transfers only
proven authored fields still owned by those Update entries into this writer's
Apply ownership using client-go's `csaupgrade.UpgradeManagedFields` on that
projection, and removes the annotation atomically. Its stock whole-Update upgrade
would also claim defaults and allocations, so those entries are retained
separately. Previous authored fields
remain known even if inputs change before first apply or a restart interrupts
execution, allowing SSA to remove obsolete ports or metadata. All other managers
and nonauthored defaults/allocations retain their ownership and values.

Legacy typed Services author their ports/selectors, Roles their rules, and
RoleBindings their subjects/roleRef; those bounded domains provide migration
provenance. Other legacy metadata without previous authorship evidence keeps the
old preservation policy. Legacy router Deployments already used SSA, whose
previous field set is durable provenance. An Update-only Deployment without
either that provenance or the POST annotation is an error, not permission to
infer authorship from all defaulted fields. Namespace control is checked
separately before each request. No force or process-local migration flag is used.

### Durable TLS revisions

The TLS Secret's `internal.skupper.io/tls-profile-context` annotation records each
profile's ordinal, `contentSHA256` (the existing checksum of Secret Data), and
`oldestValidOrdinal`. The content association is committed with the observed
Secret resourceVersion before it is published in router configuration. Observed
router revisions are recovery lower bounds, not publishable associations; a
different profile's successful write must not publish an uncommitted revision.
Recovery never lowers a durable ordinal or oldest-valid ordinal. Publication is
retried even if the Secret annotation is already settled, and persistence or
publication errors reach the resource callback's queue retry boundary.

An old context without a content digest cannot identify which contents its
ordinal described. Backfill reserves one fresh revision above the maximum Secret
and observed router revision, then persists the association. This is a one-time
revision advance even for unchanged legacy content; an unassociated new profile
starts at revision 1. Unused profile associations remain on the Secret so removal
and reintroduction cannot reuse a revision. Existing adaptors tolerate the extra
JSON fields; running an older controller as a concurrent writer or downgrading
its recovery logic does not preserve this contract. The real-API regression is
validated against Kubernetes 1.33.0 and covers interrupted Secret/config writes,
restart, stale resourceVersion rejection and zero settled mutating requests.
Certificate authoring, TLS write/mount prerequisites and independent native-output
failure progress are also tested through the registered Controller boundary.
These API checks do not establish lossless HA traffic or mixed-writer safety.

## Certificate Scope

**Key:** Certificate namespace + name. Certificates are evaluated on their own.

**Inputs:** Certificate spec, owner references and annotations. The same-name
Secret resource. CA Secret. The current time.

**Outputs:** The same-name Secret data and metadata. Certificate status.

**Preserves** Certificate key data when still valid.

## SecuredAccess Scope

**Key:** SecuredAccess namespace + name.

**Inputs:** SecuredAccess spec, metadata and status. Same-name Service and
provider resources (Route, Ingress, HTTPProxy, TLSRoute), including surviving
outputs owned by the Access. The target Certificate and all SecuredAccesses
targeting that Certificate. Controller access type configuration, provider API
availability, shared Gateway and metadata policy.

**Outputs:** Exposure Service and provider resources, SecuredAccess metadata
and status, including resolved endpoints. This scope does not author Certificates.

## SecuredAccess Certificate Scope

**Key:** Certificate namespace + name.

Multiple SecuredAccesses contribute to a single Certificate spec for Sites with
HA enabled: a single serving certificate is issued for both access points and
must contain host names for each. This scope writes the Certificate for one or
more SecuredAccess.

**Inputs:** SecuredAccess resources targeting the Certificate. The existing
Certificate. Metadata policy.

**Outputs:** The shared Certificate spec, ownership and metadata.

**Preserves:** Combined hostnames and a stable subject when multiple
SecuredAccess resources share a Certificate.

## Gateway Scope

**Key:** Controller namespace + shared Gateway name.

**Inputs:** Gateway configuration, the existing Gateway and metadata policy.

**Outputs:** The shared Gateway spec and metadata.

## AccessGrant

**Key:** AccessGrant namespace + name.

**Inputs:** AccessGrant, Site, Controller grant-server URL/CA configurations,
time for initialization/expiry.

**Outputs:** AccessGrant status

## Common Inputs: Controller Context

Some controller scoped inputs are common to all scopes: namespace control,
labels and annotation policy, grants server configurations. These are packaged
as controller context and are snapshotted along with scope input. Changes to
controller context may trigger dependent scopes.

## Logging

The logging step at the end of each scope handler should follow a consistent
set of logging practices and fields. Handlers should avoid logging statements
outside of this dedicated step. In general, the logging step should reflect at
INFO (and above) the results of the actions the scope handler took. It should
answer the questions: **What did the handler do and why? Which resources were
involved? What may need attention?**. At the DEBUG level handlers include a
final diagnostic summary answering for developers **When did a specific scope
handler run? How many actions did it run? How many failed? Did it no-op?**.

* **Log Level:** INFO for successful writes, ERROR for failed attempts, DEBUG
  for diagnostic summaries. A "settled" pass logs nothing at INFO or above.
* **Fields:**

Fields that are always present on scope handler logs.

    * `component` an existing skupper standard loosely correlated with go
      package name.
    * `scope` e.g. Certificate, Site, etc. Required.
    * `key` The queue key. Required.
    * `outcome`: succeeded, failed, unchanged for actions. succeeded or failed
      for summaries.

Fields set on action logs.

    * `kind` target resource kind.
    * `namespace` target resource namespace. (when applicable)
    * `name` target resource name.
    * `action` create, update, delete, status.
    * `operation` optional domain operation e.g. "renew" for Certificate Secret
    * `reason` optional domain action reason e.g. "hosts-changed"
    * `duration` action execution time
    * `error` diagnostic on failure.
    * `conditions` confirmed written status conditions when action=status.

Fields on summaries

    * `phase` Last phase reached (in case of early exit): key, snapshot, plan,
      execute
    * `actions` count of actions executed
    * `failed_actions` count of actions with a failed result
    * `unchanged_actions` count of actions with an unchanged result

Examples:

New Certificate: Create Secret, Update Status, Summarize
```
INFO msg="Created Secret east/api-tls for Certificate east/api-tls"
    component=kube.certificates.manager scope=Certificate key=east/api-tls
    kind=Secret namespace=east name=api-tls action=create outcome=succeeded duration=12ms
INFO msg="Updated Certificate east/api-tls status: Ready=True (Ready)"
    component=kube.certificates.manager scope=Certificate key=east/api-tls
    kind=Certificate namespace=east name=api-tls action=status outcome=succeeded duration=3ms
    conditions="[map[message:OK observed_generation:1 reason:Ready status:True type:Ready]]"
DEBUG msg="Reconciled certificate scope"
    component=kube.certificates.manager scope=Certificate key=east/api-tls phase=execute
    actions=2 failed_actions=0 unchanged_actions=0 outcome=succeeded
```

Settled Certificate: nothing needs changed
```
DEBUG msg="Reconciled certificate scope"
    component=kube.certificates.manager scope=Certificate key=east/api-tls
    phase=execute actions=0 failed_actions=0 unchanged_actions=0 outcome=succeeded
```

Expired certificate: renew Secret; keep existing Ready status
```
INFO msg="Updated Secret east/api-tls for Certificate east/api-tls"
    component=kube.certificates.manager scope=Certificate key=east/api-tls
    kind=Secret namespace=east name=api-tls
    action=update operation=renew reason=expired outcome=succeeded duration=15ms
DEBUG msg="Certificate east/api-tls status unchanged: Ready=True (Ready)"
    component=kube.certificates.manager scope=Certificate key=east/api-tls
    kind=Certificate namespace=east name=api-tls action=status outcome=unchanged duration=0ms
    conditions="[map[message:OK observed_generation:1 reason:Ready status:True type:Ready]]"
DEBUG msg="Reconciled certificate scope"
    component=kube.certificates.manager scope=Certificate key=east/api-tls phase=execute
    actions=2 failed_actions=0 unchanged_actions=1 outcome=succeeded
```
