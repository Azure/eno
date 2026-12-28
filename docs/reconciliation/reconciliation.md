# Resource Reconciliation

Reconciliation is the process where Eno continuously synchronizes your synthesized resources with the actual state in your Kubernetes cluster. The `eno-reconciler` process monitors for changes and automatically applies updates, handles deletions, and manages resource dependencies to keep your cluster in the desired state.

## What is Reconciliation?

When your synthesizer generates Kubernetes resources, reconciliation ensures those resources actually exist and match their intended configuration in your cluster. This includes:

- **Applying changes** when the actual state has diverged from the synthesized resources
- **Deleting resources** when they've been removed from the composition
- **Ordering operations** to respect dependencies between resources
- **Reporting status** as feedback for the composition status

Eno treats managed resources as **opaque** - it doesn't interpret their schemas or infer relationships between them.
There is only one exception: CRDs are always reconciled before CRs that use them, since CRs can't exist without their definitions.

### Update Strategy

By default, Eno uses [server-side apply](https://kubernetes.io/docs/reference/using-api/server-side-apply/) with conflict resolution to update resources:

> 💡 **Fallback option**: The reconciler can use client-side three-way merge by setting `--disable-ssa`

**Alternative update strategies:**

```yaml
metadata:
  annotations:
    # Use full replacement instead of patches
    eno.azure.io/replace: "true"
    
    # Prevent all updates to this resource
    eno.azure.io/disable-updates: "true"

    # Update only on a new synthesis, then keep live changes until the next synthesis.
    # Missing resources are still created. Can also be set on the Composition.
    eno.azure.io/update-only-on-synthesis: "true"

    # Prevent any mutation of this resource
    eno.azure.io/disable-reconciliation: "true"
```

### Pausing Reconciliation

Two annotations pause reconciliation. While paused, Eno doesn't create, update, or delete the resource, and a resource is paused if either annotation applies.

| Annotation | On a resource (synthesizer output) | On a Composition | On a Symphony variation |
|---|---|---|---|
| `eno.azure.io/disable-reconciliation: "true"` | Pauses that resource until the annotation is removed. | Pauses all of the Composition's resources until the annotation is removed. A resource can opt out by setting the annotation to `"false"`. | Copied to the Composition. |
| `eno.azure.io/disable-reconciliation-until: "<timestamp>"` | Pauses that resource until the timestamp. Eno doesn't remove the annotation. | Pauses all of the Composition's resources until the timestamp. Eno removes the annotation once it has expired. | Copied to the Composition and pauses until the timestamp. Eno doesn't remove it because the Symphony would restore it. |

```yaml
metadata:
  annotations:
    eno.azure.io/disable-reconciliation-until: "2026-12-23T17:00:00Z"
```

- The timestamp accepts these formats: `2006-01-02T15:04:05Z` (RFC3339), `2006-01-02 15:04:05`, `2006-01-02 15:04`, and `2006-01-02`. Values without a time zone are UTC, so a date alone means midnight UTC at the start of that day.
- The pause is evaluated against the current time whenever a resource is reconciled, even if the annotation is still present. Eno doesn't schedule a reconciliation at the timestamp: resources resume on their next reconciliation after it, for example the next resynthesis or `eno.azure.io/reconcile-interval`. Eno removes an expired Composition annotation the next time it reconciles the Composition.
- An invalid timestamp is logged and doesn't pause reconciliation.
- Shortening or removing the annotation also takes effect on each resource's next reconciliation.
- Deletions are deferred, not skipped: a resource removed by a synthesis during the pause is deleted once the pause has expired. `eno.azure.io/disable-reconciliation` instead treats a removed resource as already deleted, which leaves it in the cluster.
- The pause doesn't apply while the Composition is being deleted, so deleting a Composition still deletes its resources.
- The Composition and resource annotations don't override each other: a resource is paused while either applies. `eno.azure.io/disable-reconciliation` is unaffected: it never expires, and `"false"` on a resource doesn't override any `eno.azure.io/disable-reconciliation-until`.

### Automatic Deletion

Resources are automatically cleaned up when:
- They're no longer returned by your synthesizer
- Their parent composition is deleted

```yaml
# Prevent cascading deletion
metadata:
  annotations:
    eno.azure.io/deletion-strategy: orphan
```

### Drift Detection and Correction

By default, resources reconcile when their expected state changes or when the reconciler restarts. For resources that may drift or need regular evaluation:

```yaml
metadata:
  annotations:
    # Re-sync every 15 minutes to correct drift
    eno.azure.io/reconcile-interval: "15m"
```

## Controlling Reconciliation Order

### Readiness Checks

Readiness checks determine when resources are considered "ready" and control the order of reconciliation operations. Eno uses [CEL (Common Expression Language)](https://github.com/google/cel-go) expressions to evaluate resource readiness.

#### Basic Readiness

```yaml
metadata:
  annotations:
    # Wait for a specific status field
    eno.azure.io/readiness: self.status.foo == 'bar'
```

#### Multiple Readiness Conditions

You can define multiple readiness checks - all must be true for the resource to be considered ready:

```yaml
metadata:
  annotations:
    # Primary readiness check
    eno.azure.io/readiness: self.status.foo == 'bar'
    
    # Additional check (both must pass)
    eno.azure.io/readiness-foo: self.status.anotherField == 'ok'
```

> 💡 **Note**: When multiple checks are used, the latest transition time determines when the resource became ready.

#### Condition-Based Readiness

For precise timing, return condition objects that include `lastTransitionTime`:

```yaml
metadata:
  annotations:
    # Use the condition's exact timestamp
    eno.azure.io/readiness-condition: |
      self.status.conditions.filter(item, 
        item.type == 'Ready' && item.status == 'True'
      )
```

> 💡 **Note**: Boolean `true` results use the current system time when readiness is first detected, while condition objects use their `lastTransitionTime` field.

### Readiness Groups

Control reconciliation order by assigning resources to numbered groups:

```yaml
metadata:
  annotations:
    eno.azure.io/readiness-group: "1"
```

#### How Groups Work

- **Default group**: Resources without `readiness-group` are in group `0`
- **Ordering**: Lower numbers reconcile first: `-2` → `-1` → `0` → `1` → `2`
- **Dependencies**: Group `N+1` waits for all group `N` resources to be ready

## Sharding

The Eno reconciler watches Compositions across all namespaces by default. The following flags control its scope:
- **--composition-namespace**: Optionally limit Composition and ResourceSlice watches to the given namespace. Defaults to all namespaces, independently of `POD_NAMESPACE`.
  ```
  --composition-namespace=default
  ```
- **--composition-label-selector**: Only watch composition that match the selector.
  ```
  --composition-label-selector=some.domain.com/type=some-type
  ```
- **--resource-filter**: Only reconcile resources that pass the given cel filter expression. Both the Composition and resource are available in the evaluation context.
  ```
  --resource-filter=composition.metadata.annotations.someAnnotation == 'some-value' && self.kind == 'ConfigMap'
  ```
  > ⚠️ Changes to composition metadata (without changing the spec) will not trigger a re-evaluation of the filter.

The flags stack up and are not mutually exclusive i.e. A resource filter will only be evaluated against resources whose Composition match the label selector, which in turn is only evaluated against Compositions in the selected namespace.
## Tombstone Recovery and Inventory

- [Resource Synthesis Self-Heal and Recovery](./resource-synthesis-self-heal-and-recovery.md) describes enablement, component responsibilities, recovery decisions, failure handling, and known limitations.

## Advanced Concepts

- [Overrides](./overrides.md)
- [Patch](./patches.md)
