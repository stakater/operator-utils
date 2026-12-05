# objstate — per-object state metrics

`pkg/objstate` publishes metrics about the OBJECTS an operator manages — one
CostJob's last success, one supervisor's state, one TemplateInstance's
readiness — with correct series lifecycle: **a series exists exactly while its
object does.**

```go
import "github.com/stakater/operator-utils/observability/pkg/objstate"
```

## Why sync instruments can't do this

A sync gauge keeps exporting its last value for every attribute set ever
recorded. Delete the CostJob and its frozen `last_success` gauge keeps a
staleness alert firing forever. On raw Prometheus vectors this forces
`DeletePartialMatch` choreography at every reconcile exit and every deletion
path — machinery each operator reinvents, with the same bugs (a state
republish that resets a counter, a stale enum value that lingers).

`objstate` is that machinery once, done the OTel-native way: **observable**
instruments served by one callback that reports only the objects currently in
the `Set`. Absence is automatic. There is nothing to delete by hand.

## Model

A `Set` holds many objects of one kind, identified by a fixed tuple of
attribute keys:

```go
set, err := objstate.NewSet(pub.Meter(), "costjob", "namespace")
```

Instruments are registered once, on the Set:

| Instrument | Semantics |
|---|---|
| `Value(name, desc)` | plain per-object gauge |
| `Timestamp(name, desc)` | unix seconds, **absent until first set** — the lazy semantics freshness alerts rely on (a job that never succeeded has no last-success series to age) |
| `Enum(name, desc, key, values...)` | **one-hot** over a closed set; every object emits every value — exactly one `1` once set, **all zeros before**, so "tracked but never ran" stays expressible |
| `Condition(name, desc, reasonKey)` | `0`/`1` with the current reason as an attribute — exactly one reason series per object |
| `Counter(name, desc)` | per-object monotonic counter (reconcile storms); **survives `Put`**, dies with the object; carries the **identity attributes only**, so counting before the first `Put` does not change its labels |

Object lifecycle:

```go
// Replaces the object's whole state: anything not set inside fn is gone after,
// so a stale enum value or condition reason CANNOT linger. Counters survive.
err := set.Put(objstate.ID{"daily", "finops"},
    []attribute.KeyValue{attribute.String("type", "ResourceCostCollection")},
    func(st *objstate.State) {
        st.Enum(status, "Failed")
        st.Timestamp(lastSuccess, t)      // only when there was one
        st.Condition(ready, false, "OpenCostUnreachable")
        st.Value(renderedResources, 7)
    })

err = set.Inc(reconciles, objstate.ID{"daily", "finops"}) // may precede Put, or run inside fn

err = set.Delete(objstate.ID{"daily", "finops"}) // every series vanishes next scrape
```

Names are validated with the module's `naming` rules (reserved prefixes
rejected); duplicate names on one Set are rejected across instrument kinds,
including two names that would be one family on `/metrics` (a counter is
served as `name_total`). The Set does not see names registered through
`CustomMetrics` or directly on the Prometheus registry, so keep those
distinct yourself.

`Put` returns an error, and keeps the object's previous state, when fn uses
a nil handle (check every registration error), sets an enum value outside
its set, or when an extra attribute key repeats or shadows an identity,
enum or condition reason key. A zero `time.Time` leaves a timestamp absent.
An object that was only counted (`Inc` before any `Put`) emits no enum
presence until its first `Put`.

All Set methods are safe for concurrent use, including registration while a
scrape runs, and fn may call back into the Set (fn runs without the Set's
lock). The `*State` passed to fn is valid only while fn runs. The callback
serves every instrument from one consistent snapshot. Register instruments
before the first `Put`: each registration re-installs the callback, so a
scrape that races it can miss one cycle.

## Worked example: a CostJob freshness pipeline

```go
// At startup - a dropped error leaves a nil handle, which every later Put
// rejects:
set, err := objstate.NewSet(pub.Meter(), "costjob", "namespace")
if err != nil {
    return err
}
lastSuccess, err := set.Timestamp(
    "finops_costjob_last_successful_execution_timestamp_seconds",
    "Unix time of the last successful collection; absent until one succeeds.")
if err != nil {
    return err
}
status, err := set.Enum(
    "finops_costjob_last_execution_status",
    "One-hot over the execution status enum; all-zero = never executed.",
    "status", "Success", "Failed", "Error", "Pending")
if err != nil {
    return err
}

// In Reconcile, after reading the CR status. A status outside the enum's
// set (a new CRD value) makes Put fail rather than read as "never executed":
err = set.Put(objstate.ID{cj.Name, cj.Namespace},
    []attribute.KeyValue{attribute.String("type", string(cj.Spec.Type))},
    func(st *objstate.State) {
        if t := cj.Status.LastSuccessfulExecutionTime; t != nil {
            st.Timestamp(lastSuccess, t.Time)
        }
        if s := cj.Status.LastExecutionStatus; s != "" {
            st.Enum(status, string(s))
        }
    })

// In the NotFound branch:
err = set.Delete(objstate.ID{req.Name, req.Namespace})
```

Alert on it with `time() - ..._timestamp_seconds > <threshold>` and
`max by (...) (status) >= 0 unless on (...) ..._timestamp_seconds` — the
all-zero presence and the lazy timestamp make both expressions sound.

## Reconcile storms

```go
reconciles, err := set.Counter("template_operator_instance_reconciles_total",
    "Reconciles of this instance - topk(rate(...)) names the stormer.")
if err != nil {
    return err
}
// first statement after a successful Get, before any branch:
_ = set.Inc(reconciles, objstate.ID{obj.Name, obj.Namespace})
```

controller-runtime's totals are per controller; one hot object hides in the
aggregate. A per-object counter that `Put` cannot reset and deletion removes
is the storm signal done right.
