// Package objstate publishes per-OBJECT state metrics with correct series
// lifecycle: a series exists exactly while its object does.
//
// Sync instruments cannot do this - once an attribute set is recorded, its
// last value is exported forever, so a deleted CostJob/Supervisor/
// TemplateInstance would keep its gauges (and keep its alerts firing)
// indefinitely. Every MTO operator therefore hand-rolled the same
// delete-with-the-CR machinery on raw Prometheus vectors. This package is
// that machinery, once, built the OTel-native way: observable instruments
// whose callback reports only the objects currently in the Set, so absence
// is automatic and there is nothing to delete by hand.
//
// A Set holds many objects of one kind, identified by a fixed tuple of
// attribute keys. Put replaces an object's whole state (stale enum values or
// condition reasons cannot linger - replacement is the hygiene), Delete drops
// every series of the object across all instruments, and counters survive Put
// (a per-reconcile state republish must never reset a reconcile counter).
package objstate

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/stakater/operator-utils/observability/pkg/naming"
)

// ID is an object's identity: one value per identity key, in the order the
// keys were given to NewSet.
type ID []string

// Set publishes the state of many objects of one kind.
type Set struct {
	meter  metric.Meter
	idKeys []string

	// regMu serialises registration, which calls the meter. The meter takes
	// the SDK pipeline lock, and a collection holds that lock while observe
	// waits on mu, so the meter must never be called under mu. names and
	// registration are guarded by regMu alone; the instrument slices are
	// written under both and read under either.
	regMu        sync.Mutex
	names        map[string]struct{}
	registration metric.Registration

	mu         sync.RWMutex
	values     []*Value
	timestamps []*Timestamp
	enums      []*Enum
	conditions []*Condition
	counters   []*Counter
	objects    map[string]*object
}

// Value is a plain per-object gauge.
type Value struct{ inst metric.Float64Observable }

// Timestamp is a per-object unix-seconds gauge, absent until first set - the
// lazy-registration semantics freshness alerts rely on (a job that never
// succeeded has no last-success series to age).
type Timestamp struct{ inst metric.Float64Observable }

// Enum is a one-hot gauge over a closed value set. Every object in the Set
// emits every enum value - exactly one 1 once set, all zeros before - so
// "tracked but never transitioned" stays expressible.
type Enum struct {
	inst   metric.Float64Observable
	name   string
	key    string
	values []string
}

// Condition is a 0/1 gauge carrying its current reason as an attribute -
// exactly one reason series per object, absent until first set.
type Condition struct {
	inst metric.Float64Observable
	key  string
}

// Counter is a per-object monotonic counter (reconcile storms). It survives
// Put and is dropped only by Delete.
type Counter struct {
	inst metric.Float64Observable
}

type condVal struct {
	ok     bool
	reason string
}

// object's attribute sets are built once, when it is written, not on every
// collection: the identity set (counters carry only identity, so their labels
// do not change at the first Put) and the full set with the extra attributes.
type object struct {
	idAttrs    attribute.Set
	attrs      attribute.Set
	kvs        []attribute.KeyValue // attrs as a slice, the base of enum and reason series
	put        bool                 // written by Put, not only counted by Add
	values     map[*Value]float64
	timestamps map[*Timestamp]float64
	enums      map[*Enum]string
	conditions map[*Condition]condVal
	counters   map[*Counter]float64
}

// NewSet creates a Set whose objects are identified by the given attribute
// keys (at least one; each validated like any attribute key).
func NewSet(meter metric.Meter, identityKeys ...string) (*Set, error) {
	if meter == nil {
		return nil, fmt.Errorf("objstate: meter must not be nil")
	}
	if len(identityKeys) == 0 {
		return nil, fmt.Errorf("objstate: at least one identity key is required")
	}
	for _, k := range identityKeys {
		if err := naming.ValidateAttributeKey(k); err != nil {
			return nil, fmt.Errorf("objstate: identity key %q: %w", k, err)
		}
	}
	return &Set{
		meter:   meter,
		idKeys:  identityKeys,
		names:   map[string]struct{}{},
		objects: map[string]*object{},
	}, nil
}

// promNamer mirrors the Prometheus reader's translation (as publisher's
// CustomMetrics does): a counter is served as name+"_total", so "x" and
// "x_total" would be one /metrics family and break every scrape.
var promNamer = otlptranslator.NewMetricNamer("", otlptranslator.UnderscoreEscapingWithSuffixes)

// reserve claims name and the name it will carry on /metrics, returning the
// claimed keys for release. Called under regMu.
func (s *Set) reserve(name string, counter bool) ([]string, error) {
	if err := naming.ValidateMetricName(name); err != nil {
		return nil, err
	}
	var typ otlptranslator.MetricType = otlptranslator.MetricTypeGauge
	if counter {
		typ = otlptranslator.MetricTypeMonotonicCounter
	}
	promName, err := promNamer.Build(otlptranslator.Metric{Name: name, Type: typ})
	if err != nil {
		return nil, fmt.Errorf("objstate: metric %q cannot be exposed on /metrics: %w", name, err)
	}
	keys := []string{name}
	if promName != name {
		keys = append(keys, promName)
	}
	for _, k := range keys {
		if _, dup := s.names[k]; dup {
			return nil, fmt.Errorf("objstate: metric %q collides with a metric already registered on this Set (as %q)", name, k)
		}
	}
	for _, k := range keys {
		s.names[k] = struct{}{}
	}
	return keys, nil
}

func (s *Set) release(keys []string) {
	for _, k := range keys {
		delete(s.names, k)
	}
}

// checkLabelKey rejects an instrument attribute key that would shadow an
// identity key and so merge distinct objects into one series.
func (s *Set) checkLabelKey(what, key string) error {
	if err := naming.ValidateAttributeKey(key); err != nil {
		return fmt.Errorf("objstate: %s %q: %w", what, key, err)
	}
	if slices.Contains(s.idKeys, key) {
		return fmt.Errorf("objstate: %s %q is an identity key", what, key)
	}
	return nil
}

// register claims name, creates the instrument and installs it with add,
// then re-registers the Set's callback. On failure it undoes everything with
// remove and returns the error, so no handle escapes a failed registration.
func (s *Set) register(name, description string, counter bool,
	add func(metric.Float64Observable), remove func(),
) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	keys, err := s.reserve(name, counter)
	if err != nil {
		return err
	}
	var inst metric.Float64Observable
	if counter {
		inst, err = s.meter.Float64ObservableCounter(name, metric.WithDescription(description))
	} else {
		inst, err = s.meter.Float64ObservableGauge(name, metric.WithDescription(description))
	}
	if err != nil {
		s.release(keys)
		return err
	}
	s.mu.Lock()
	add(inst)
	s.mu.Unlock()
	if err := s.reregister(); err != nil {
		s.mu.Lock()
		remove()
		s.mu.Unlock()
		s.release(keys)
		_ = s.reregister() // restore the callback for the instruments that remain
		return err
	}
	return nil
}

// reregister (re)installs the single callback that serves every instrument of
// the Set, so all series of an object come from one consistent snapshot.
// Called under regMu only. The old callback is removed before the new one is
// installed - never both at once, which would double observable counters - so
// a collection racing a registration may see no series for that one cycle.
func (s *Set) reregister() error {
	if s.registration != nil {
		if err := s.registration.Unregister(); err != nil {
			return err
		}
		s.registration = nil
	}
	obs := make([]metric.Observable, 0,
		len(s.values)+len(s.timestamps)+len(s.enums)+len(s.conditions)+len(s.counters))
	for _, i := range s.values {
		obs = append(obs, i.inst)
	}
	for _, i := range s.timestamps {
		obs = append(obs, i.inst)
	}
	for _, i := range s.enums {
		obs = append(obs, i.inst)
	}
	for _, i := range s.conditions {
		obs = append(obs, i.inst)
	}
	for _, i := range s.counters {
		obs = append(obs, i.inst)
	}
	if len(obs) == 0 {
		return nil
	}
	reg, err := s.meter.RegisterCallback(s.observe, obs...)
	if err != nil {
		return err
	}
	s.registration = reg
	return nil
}

// Value registers a plain per-object gauge.
func (s *Set) Value(name, description string) (*Value, error) {
	v := &Value{}
	if err := s.register(name, description, false,
		func(i metric.Float64Observable) { v.inst = i; s.values = append(s.values, v) },
		func() { s.values = s.values[:len(s.values)-1] }); err != nil {
		return nil, err
	}
	return v, nil
}

// Timestamp registers a per-object unix-seconds gauge, absent until set.
func (s *Set) Timestamp(name, description string) (*Timestamp, error) {
	t := &Timestamp{}
	if err := s.register(name, description, false,
		func(i metric.Float64Observable) { t.inst = i; s.timestamps = append(s.timestamps, t) },
		func() { s.timestamps = s.timestamps[:len(s.timestamps)-1] }); err != nil {
		return nil, err
	}
	return t, nil
}

// Enum registers a one-hot gauge over the closed value set, keyed by the given
// attribute. Every object emits every value: one 1 once set, all zeros before.
func (s *Set) Enum(name, description, key string, values ...string) (*Enum, error) {
	if err := s.checkLabelKey("enum key", key); err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("objstate: enum %q needs at least one value", name)
	}
	for i, v := range values {
		// "" would make every never-set object report it, erasing the
		// all-zero presence signal.
		if v == "" || slices.Contains(values[:i], v) {
			return nil, fmt.Errorf("objstate: enum %q: values must be non-empty and distinct, got %q", name, values)
		}
	}
	e := &Enum{name: name, key: key, values: append([]string(nil), values...)}
	if err := s.register(name, description, false,
		func(i metric.Float64Observable) { e.inst = i; s.enums = append(s.enums, e) },
		func() { s.enums = s.enums[:len(s.enums)-1] }); err != nil {
		return nil, err
	}
	return e, nil
}

// Condition registers a 0/1 gauge carrying its current reason under the given
// attribute key - one reason series per object, absent until set.
func (s *Set) Condition(name, description, reasonKey string) (*Condition, error) {
	if err := s.checkLabelKey("condition reason key", reasonKey); err != nil {
		return nil, err
	}
	c := &Condition{key: reasonKey}
	if err := s.register(name, description, false,
		func(i metric.Float64Observable) { c.inst = i; s.conditions = append(s.conditions, c) },
		func() { s.conditions = s.conditions[:len(s.conditions)-1] }); err != nil {
		return nil, err
	}
	return c, nil
}

// Counter registers a per-object monotonic counter. It survives Put and is
// dropped only when the object is.
func (s *Set) Counter(name, description string) (*Counter, error) {
	c := &Counter{}
	if err := s.register(name, description, true,
		func(i metric.Float64Observable) { c.inst = i; s.counters = append(s.counters, c) },
		func() { s.counters = s.counters[:len(s.counters)-1] }); err != nil {
		return nil, err
	}
	return c, nil
}

// State is the write surface inside Put. It is valid only while fn runs;
// writes through a State kept after Put returns are ignored. A write Put
// cannot honour (a nil handle, an enum value outside its set) makes Put
// return an error and leave the object's previous state in place.
type State struct {
	o   *object
	err error
}

// usable reports whether a write may proceed, recording a nil handle - the
// usual sign of a dropped registration error - as Put's error.
func (st *State) usable(nilHandle bool, kind string) bool {
	if st.o == nil || st.err != nil {
		return false
	}
	if nilHandle {
		st.err = fmt.Errorf("objstate: nil %s handle (was its registration error dropped?)", kind)
		return false
	}
	return true
}

// Value sets a plain gauge for the object.
func (st *State) Value(v *Value, val float64) {
	if st.usable(v == nil, "Value") {
		st.o.values[v] = val
	}
}

// Timestamp sets a timestamp gauge for the object. A zero time means never:
// the series stays absent.
func (st *State) Timestamp(t *Timestamp, at time.Time) {
	if !st.usable(t == nil, "Timestamp") {
		return
	}
	if at.IsZero() {
		delete(st.o.timestamps, t)
		return
	}
	st.o.timestamps[t] = float64(at.Unix())
}

// Enum sets the object's current enum value. A value outside the registered
// set fails the Put: it would export all zeros, which reads as "never set".
func (st *State) Enum(e *Enum, value string) {
	if !st.usable(e == nil, "Enum") {
		return
	}
	if !slices.Contains(e.values, value) {
		st.err = fmt.Errorf("objstate: enum %q: value %q is not one of %q", e.name, value, e.values)
		return
	}
	st.o.enums[e] = value
}

// Condition sets the object's condition status and current reason.
func (st *State) Condition(c *Condition, ok bool, reason string) {
	if st.usable(c == nil, "Condition") {
		st.o.conditions[c] = condVal{ok: ok, reason: reason}
	}
}

// Put replaces the object's state: everything not set inside fn is gone after
// (stale enum values or condition reasons cannot linger), except counters,
// which survive. extraAttrs are constant per-object attributes applied to
// every series of the object (a CostJob's type, a supervisor's kind).
//
// fn runs without the Set's lock held, so it may call back into the Set.
func (s *Set) Put(id ID, extraAttrs []attribute.KeyValue, fn func(*State)) error {
	key, err := s.keyFor(id)
	if err != nil {
		return err
	}
	for i, kv := range extraAttrs {
		k := string(kv.Key)
		if err := s.checkLabelKey("extra attribute key", k); err != nil {
			return err
		}
		if slices.ContainsFunc(extraAttrs[:i], func(o attribute.KeyValue) bool { return o.Key == kv.Key }) {
			return fmt.Errorf("objstate: extra attribute key %q given twice", k)
		}
	}
	fresh := s.newObject(id, extraAttrs)
	fresh.put = true
	if fn != nil {
		st := &State{o: fresh}
		fn(st)
		st.o = nil
		if st.err != nil {
			return st.err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, kv := range extraAttrs {
		for _, e := range s.enums {
			if string(kv.Key) == e.key {
				return fmt.Errorf("objstate: extra attribute key %q is enum %q's key", kv.Key, e.name)
			}
		}
		for _, c := range s.conditions {
			if string(kv.Key) == c.key {
				return fmt.Errorf("objstate: extra attribute key %q is a condition reason key", kv.Key)
			}
		}
	}
	if prev, ok := s.objects[key]; ok {
		fresh.counters = prev.counters
	}
	s.objects[key] = fresh
	return nil
}

// Add increments the object's counter, creating the object if it is not
// tracked yet - a deletion-path reconcile may count before any Put. Counters
// carry the identity attributes only, so a later Put does not change their
// labels, and an object that was only counted emits no enum presence.
func (s *Set) Add(c *Counter, id ID, delta float64) error {
	if c == nil {
		return fmt.Errorf("objstate: nil Counter handle (was its registration error dropped?)")
	}
	if math.IsNaN(delta) || math.IsInf(delta, 0) || delta < 0 {
		return fmt.Errorf("objstate: counter delta must be finite and non-negative, got %v", delta)
	}
	key, err := s.keyFor(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[key]
	if !ok {
		o = s.newObject(id, nil)
		s.objects[key] = o
	}
	o.counters[c] += delta
	return nil
}

// Inc is Add with a delta of 1.
func (s *Set) Inc(c *Counter, id ID) error { return s.Add(c, id, 1) }

// Delete drops the object: every series of every instrument vanishes at the
// next collection. Deleting an untracked object is a no-op.
func (s *Set) Delete(id ID) error {
	key, err := s.keyFor(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

func (s *Set) keyFor(id ID) (string, error) {
	if len(id) != len(s.idKeys) {
		return "", fmt.Errorf("objstate: identity needs %d value(s) (%v), got %d",
			len(s.idKeys), s.idKeys, len(id))
	}
	key := ""
	for _, v := range id {
		key += v + "\x00"
	}
	return key, nil
}

func (s *Set) newObject(id ID, extraAttrs []attribute.KeyValue) *object {
	kvs := make([]attribute.KeyValue, 0, len(id)+len(extraAttrs))
	for i, k := range s.idKeys {
		kvs = append(kvs, attribute.String(k, id[i]))
	}
	idAttrs := attribute.NewSet(kvs...)
	attrs := attribute.NewSet(append(kvs, extraAttrs...)...)
	return &object{
		idAttrs:    idAttrs,
		attrs:      attrs,
		kvs:        attrs.ToSlice(),
		values:     map[*Value]float64{},
		timestamps: map[*Timestamp]float64{},
		enums:      map[*Enum]string{},
		conditions: map[*Condition]condVal{},
		counters:   map[*Counter]float64{},
	}
}

// withKV is the object's attributes plus one more; the full slice expression
// makes append copy, so o.kvs is never written.
func (o *object) withKV(kv attribute.KeyValue) metric.MeasurementOption {
	return metric.WithAttributes(append(o.kvs[:len(o.kvs):len(o.kvs)], kv)...)
}

// observe serves every instrument from one consistent snapshot of the Set.
func (s *Set) observe(_ context.Context, obs metric.Observer) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, o := range s.objects {
		all := metric.WithAttributeSet(o.attrs)
		for inst, v := range o.values {
			obs.ObserveFloat64(inst.inst, v, all)
		}
		for inst, v := range o.timestamps {
			obs.ObserveFloat64(inst.inst, v, all)
		}
		if o.put {
			for _, e := range s.enums {
				current := o.enums[e] // "" when never set: all zeros, the presence signal
				for _, val := range e.values {
					f := 0.0
					if current == val {
						f = 1.0
					}
					obs.ObserveFloat64(e.inst, f, o.withKV(attribute.String(e.key, val)))
				}
			}
		}
		for inst, cv := range o.conditions {
			f := 0.0
			if cv.ok {
				f = 1.0
			}
			obs.ObserveFloat64(inst.inst, f, o.withKV(attribute.String(inst.key, cv.reason)))
		}
		ids := metric.WithAttributeSet(o.idAttrs)
		for inst, v := range o.counters {
			obs.ObserveFloat64(inst.inst, v, ids)
		}
	}
	return nil
}
