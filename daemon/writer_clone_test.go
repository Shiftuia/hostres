//go:build linux

package daemon

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/Shiftuia/hostres/policy"
)

// cloneDeepFields lists every writerState field whose type holds a map, slice, pointer or interface
// somewhere inside it. clone must give the next snapshot its own copy of each, so that the writer
// mutating the next state never changes the committed snapshot (INV-1).
var cloneDeepFields = []string{
	"renderMinor",
	"sessionDeadlines",
	"sessionPendingEnd",
	"leaseGrantedBoot",
	"leasePublished",
	"queuedAlerts",
	"grantedAlerts",
	"drainingAlerts",
	"recentMemGrantDeadlines",
	"strayOrigins",
	"strayTriggered",
	"strayStopAlerted",
	"straysKilled",
	"metricsAlerts",
	"paused",
	"switches",
	"sessionHolders",
	"phaseBStoppedUnits",
	"phaseBOrphanedUnits",
	"preparing",
	"prepCleanup",
	"orphanCharges",
	"leaseRetryAt",
	"leaseMemBaseline",
	"leaseCgroupID",
	"leaseCountersLost",
	"gpuHolders",
	"gpuScan",
	"unleasedSlices",
}

// cloneSharedFields are reference-typed writerState fields that both snapshots deliberately share,
// with the reason. Nothing else may be shared.
var cloneSharedFields = map[string]string{
	"prepWaitCh": "the reply channel of the one in-flight preparation; whichever snapshot completes it answers the same waiter",
}

// writerStateField returns the named field of ws as a settable value, unexported or not.
func writerStateField(ws *writerState, name string) reflect.Value {
	return settable(reflect.ValueOf(ws).Elem().FieldByName(name))
}

func settable(v reflect.Value) reflect.Value {
	if v.CanSet() {
		return v
	}
	return reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
}

// holdsReference reports whether a value of type t can share memory with a copy made by assignment.
func holdsReference(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Map, reflect.Slice, reflect.Pointer, reflect.Chan, reflect.Interface, reflect.Func, reflect.UnsafePointer:
		return true
	case reflect.Array:
		return holdsReference(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if holdsReference(t.Field(i).Type) {
				return true
			}
		}
	default:
	}
	return false
}

// fillValue sets every reachable leaf of the addressable value v to a non-zero value derived from
// seed: maps get one entry, slices one element, pointers a target. The same seed gives a
// DeepEqual result every time.
func fillValue(v reflect.Value, seed int, path string) error {
	v = settable(v)
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(seed))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		v.SetUint(uint64(seed))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(seed))
	case reflect.String:
		v.SetString(fmt.Sprintf("s%d", seed))
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		if err := fillValue(p.Elem(), seed, path+"*"); err != nil {
			return err
		}
		v.Set(p)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k := reflect.New(v.Type().Key()).Elem()
		if err := fillValue(k, seed, path+"[key]"); err != nil {
			return err
		}
		e := reflect.New(v.Type().Elem()).Elem()
		if err := fillValue(e, seed, path+"[value]"); err != nil {
			return err
		}
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		if err := fillValue(s.Index(0), seed, path+"[0]"); err != nil {
			return err
		}
		v.Set(s)
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if err := fillValue(v.Index(i), seed, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if err := fillValue(v.Field(i), seed, path+"."+v.Type().Field(i).Name); err != nil {
				return err
			}
		}
	case reflect.Interface:
		// The writer stores only strings and timestamps in interface fields.
		if v.NumMethod() != 0 {
			return fmt.Errorf("%s: interface type %s with methods is unknown to this test", path, v.Type())
		}
		v.Set(reflect.ValueOf(fmt.Sprintf("i%d", seed)))
	case reflect.Chan:
		v.Set(reflect.MakeChan(v.Type(), 0))
	default:
		return fmt.Errorf("%s: kind %s (%s) is unknown to this test", path, v.Kind(), v.Type())
	}
	return nil
}

// mutateValue changes every reachable leaf of v in place, writing through maps, slices, pointers
// and interfaces, and adds one entry to every map. Channels are left alone.
func mutateValue(v reflect.Value) {
	if v.CanAddr() {
		v = settable(v)
	}
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(v.Int() + 1000)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		v.SetUint(v.Uint() + 1000)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(v.Float() + 1000)
	case reflect.String:
		v.SetString(v.String() + "-mutated")
	case reflect.Pointer:
		if !v.IsNil() {
			mutateValue(v.Elem())
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		for _, k := range v.MapKeys() {
			e := reflect.New(v.Type().Elem()).Elem()
			e.Set(v.MapIndex(k))
			mutateValue(e)
			v.SetMapIndex(k, e)
		}
		k := reflect.New(v.Type().Key()).Elem()
		e := reflect.New(v.Type().Elem()).Elem()
		if fillValue(k, 7777, "") == nil && fillValue(e, 7777, "") == nil {
			v.SetMapIndex(k, e)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			mutateValue(v.Index(i))
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			mutateValue(v.Field(i))
		}
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		inner := v.Elem()
		switch inner.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice:
			mutateValue(inner)
		default:
			if v.CanSet() {
				e := reflect.New(inner.Type()).Elem()
				e.Set(inner)
				mutateValue(e)
				v.Set(e)
			}
		}
	default:
		// Channels stay shared by design; fillValue rejects every other kind.
	}
}

// sharedReferences lists every map, slice, pointer or channel reachable from a that is the same
// memory as its counterpart in b.
func sharedReferences(a, b reflect.Value, path string) []string {
	if a.Kind() != b.Kind() {
		return nil
	}
	var out []string
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return nil
		}
		if a.Pointer() == b.Pointer() {
			return []string{path}
		}
		return sharedReferences(a.Elem(), b.Elem(), "*"+path)
	case reflect.Chan:
		if !a.IsNil() && a.Pointer() == b.Pointer() {
			return []string{path}
		}
	case reflect.Map:
		if a.IsNil() || b.IsNil() {
			return nil
		}
		if a.Pointer() == b.Pointer() {
			return []string{path}
		}
		for _, k := range a.MapKeys() {
			bv := b.MapIndex(k)
			if bv.IsValid() {
				out = append(out, sharedReferences(a.MapIndex(k), bv, fmt.Sprintf("%s[%v]", path, k))...)
			}
		}
	case reflect.Slice:
		if a.Cap() > 0 && b.Cap() > 0 && a.Pointer() == b.Pointer() {
			return []string{path}
		}
		for i := 0; i < min(a.Len(), b.Len()); i++ {
			out = append(out, sharedReferences(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i))...)
		}
	case reflect.Array:
		for i := 0; i < a.Len(); i++ {
			out = append(out, sharedReferences(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i))...)
		}
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			out = append(out, sharedReferences(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name)...)
		}
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return nil
		}
		return sharedReferences(a.Elem(), b.Elem(), path)
	default:
	}
	return out
}

func filledWriterState() (writerState, error) {
	var ws writerState
	if err := fillValue(reflect.ValueOf(&ws).Elem(), 1, "writerState"); err != nil {
		return writerState{}, err
	}
	return ws, nil
}

// cloneProblems fills every field of a writerState, clones it with cloneFn and reports each way the
// copy falls short: a field that differs right after cloning, a reference the two states share,
// and a field of the original that changes when every leaf of the copy is mutated.
func cloneProblems(cloneFn func(writerState) writerState) ([]string, error) {
	orig, err := filledWriterState()
	if err != nil {
		return nil, err
	}
	want, err := filledWriterState()
	if err != nil {
		return nil, err
	}
	cp := cloneFn(orig)

	var problems []string
	t := reflect.TypeFor[writerState]()
	for i := 0; i < t.NumField(); i++ {
		name := t.Field(i).Name
		if _, shared := cloneSharedFields[name]; shared {
			continue
		}
		got := writerStateField(&cp, name).Interface()
		if !reflect.DeepEqual(got, writerStateField(&want, name).Interface()) {
			problems = append(problems, fmt.Sprintf("%s: the clone differs from the original: %#v", name, got))
		}
		for _, p := range sharedReferences(writerStateField(&orig, name), writerStateField(&cp, name), name) {
			problems = append(problems, fmt.Sprintf("%s: shared between the original and the clone", p))
		}
	}

	mutateValue(reflect.ValueOf(&cp).Elem())
	for i := 0; i < t.NumField(); i++ {
		name := t.Field(i).Name
		if _, shared := cloneSharedFields[name]; shared {
			continue
		}
		got := writerStateField(&orig, name).Interface()
		if !reflect.DeepEqual(got, writerStateField(&want, name).Interface()) {
			problems = append(problems, fmt.Sprintf("%s: mutating the clone changed the original to %#v", name, got))
		}
	}
	return problems, nil
}

func TestWriterStateCloneKnowsEveryReferenceField(t *testing.T) {
	ty := reflect.TypeFor[writerState]()
	present := map[string]bool{}
	for i := 0; i < ty.NumField(); i++ {
		f := ty.Field(i)
		present[f.Name] = true
		if !holdsReference(f.Type) {
			continue
		}
		_, shared := cloneSharedFields[f.Name]
		if !shared && !slices.Contains(cloneDeepFields, f.Name) {
			t.Errorf("writerState.%s (%s) holds a map, slice, pointer, channel or interface the clone test does not know: make clone deep-copy it and add it to cloneDeepFields, or justify sharing it in cloneSharedFields", f.Name, f.Type)
		}
	}
	for _, name := range cloneDeepFields {
		if !present[name] {
			t.Errorf("cloneDeepFields names %s, which writerState no longer has", name)
		} else if f, _ := ty.FieldByName(name); !holdsReference(f.Type) {
			t.Errorf("cloneDeepFields names %s, whose type %s holds no reference", name, f.Type)
		}
	}
	for name := range cloneSharedFields {
		if !present[name] {
			t.Errorf("cloneSharedFields names %s, which writerState no longer has", name)
		}
		if slices.Contains(cloneDeepFields, name) {
			t.Errorf("%s is listed both as deep-copied and as shared", name)
		}
	}
	if _, err := filledWriterState(); err != nil {
		t.Errorf("writerState holds a field this test cannot fill: %v", err)
	}
}

func TestWriterStateCloneDeepCopiesEveryField(t *testing.T) {
	problems, err := cloneProblems(writerState.clone)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// TestWriterStateCloneCheckCatchesBrokenClones proves the check above fails for a clone that shares
// any one deep field with the original, or shares the values inside a copied map.
func TestWriterStateCloneCheckCatchesBrokenClones(t *testing.T) {
	assertCaught := func(t *testing.T, broken func(writerState) writerState, field string) {
		t.Helper()
		problems, err := cloneProblems(broken)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range problems {
			if strings.HasPrefix(p, field+":") || strings.HasPrefix(p, field+".") ||
				strings.HasPrefix(p, field+"[") || strings.HasPrefix(p, "*"+field) {
				return
			}
		}
		t.Errorf("a clone sharing %s passed the check; problems: %q", field, problems)
	}

	t.Run("plain struct copy", func(t *testing.T) {
		problems, err := cloneProblems(func(ws writerState) writerState { return ws })
		if err != nil {
			t.Fatal(err)
		}
		if len(problems) == 0 {
			t.Fatal("a clone that copies only the struct passed the check")
		}
	})

	for _, name := range cloneDeepFields {
		t.Run("shares "+name, func(t *testing.T) {
			assertCaught(t, func(ws writerState) writerState {
				cp := ws.clone()
				writerStateField(&cp, name).Set(writerStateField(&ws, name))
				return cp
			}, name)
		})
	}

	t.Run("shares the reason slices inside leasePublished", func(t *testing.T) {
		assertCaught(t, func(ws writerState) writerState {
			cp := ws.clone()
			cp.leasePublished = make(map[string][]policy.Reason, len(ws.leasePublished))
			for k, v := range ws.leasePublished {
				cp.leasePublished[k] = v
			}
			return cp
		}, "leasePublished")
	})

	t.Run("shares the holders inside gpuScan", func(t *testing.T) {
		assertCaught(t, func(ws writerState) writerState {
			cp := ws.clone()
			cp.gpuScan.Unleased = ws.gpuScan.Unleased
			return cp
		}, "gpuScan")
	})

	t.Run("drops a map entry", func(t *testing.T) {
		assertCaught(t, func(ws writerState) writerState {
			cp := ws.clone()
			cp.sessionHolders = map[string]string{}
			return cp
		}, "sessionHolders")
	})
}
