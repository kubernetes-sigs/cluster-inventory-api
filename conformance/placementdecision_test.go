/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package conformance

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	cp "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"
	cpfake "sigs.k8s.io/cluster-inventory-api/client/clientset/versioned/fake"
)

const (
	testDecisions = "decisions"
	testScheduler = "scheduler"
	// testSampleSlice is how messages name sampleDecision("d", ...).
	testSampleSlice = testDecisions + "/d"
)

func sampleDecision(name, scheduler string) *cp.PlacementDecision {
	return &cp.PlacementDecision{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       testDecisions,
			UID:             types.UID(name + "-uid"),
			ResourceVersion: "1",
		},
		Decisions: []cp.ClusterDecision{
			{ClusterProfileRef: cp.ClusterProfileReference{Name: "a", Namespace: testInventory}},
		},
		SchedulerName: scheduler,
	}
}

// decisionSlice is one slice of a decision that meets every check: it is keyed,
// indexed, named after its index, workload scoped, and explains each choice.
func decisionSlice(index int, profiles ...string) *cp.PlacementDecision {
	return namedDecisionSlice("app-"+strconv.Itoa(index), index, profiles...)
}

func namedDecisionSlice(name string, index int, profiles ...string) *cp.PlacementDecision {
	d := sampleDecision(name, testScheduler)
	d.Labels = map[string]string{
		cp.DecisionKeyLabel:   "app",
		cp.DecisionIndexLabel: strconv.Itoa(index),
		cp.PlacementKeyLabel:  "app",
	}
	d.Decisions = nil
	for _, name := range profiles {
		d.Decisions = append(d.Decisions, cp.ClusterDecision{
			ClusterProfileRef: cp.ClusterProfileReference{Name: name, Namespace: testInventory},
			Reason:            "selected",
		})
	}
	return d
}

// decisionOptions serves both APIs, seeds two ClusterProfiles plus the given
// decisions, and selects the PlacementDecision profile with no claimed features.
func decisionOptions(
	t *testing.T,
	decisions ...runtime.Object,
) (Options, *kubefake.Clientset, *cpfake.Clientset) {
	t.Helper()
	profiles := []runtime.Object{sampleProfile("a", testInventory, "id-a"), sampleProfile("b", testInventory, "id-b")}
	o, k, c := sampleOptions(append(profiles, decisions...)...)
	if err := k.Tracker().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testDecisions}}); err != nil {
		t.Fatal(err)
	}
	k.Resources[0].APIResources = append(k.Resources[0].APIResources, metav1.APIResource{
		Name:       cp.PlacementDecisionSchemeGroupVersionResource.Resource,
		Kind:       cp.PlacementDecisionKind,
		Namespaced: true,
	})
	o.DecisionNamespace = testDecisions
	o.SchedulerName = testScheduler
	o.APIs = []string{PlacementDecisionAPI}
	o.SupportedFeatures = nil
	return o, k, c
}

func TestUnitDefaultSelectionIsClusterProfile(t *testing.T) {
	o, _, _ := decisionOptions(t, sampleDecision("d", testScheduler))
	o.APIs = nil
	o.SupportedFeatures = SupportedFeatureNames()
	reports, err := RunAll(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Profiles[0].Name != ProducerProfile {
		t.Fatalf("default selection changed: %+v", reports)
	}
	if len(reports[0].Environment.ObservedDecisions) != 0 || reports[0].Environment.DecisionNamespace != "" {
		t.Fatalf("ClusterProfile report carries PlacementDecision inputs: %+v", reports[0].Environment)
	}
}

func TestUnitPlacementDecisionRun(t *testing.T) {
	o, k, c := decisionOptions(t, decisionSlice(1, "b"), decisionSlice(0, "a"), sampleDecision("other", testOther))
	o.SupportedFeatures = featuresOf(placementDecisionCatalog)
	r, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	p := r.Profiles[0]
	if p.Name != PlacementDecisionProducerProfile || p.Statistics.Passed != len(placementDecisionCatalog) {
		t.Fatalf("unexpected report: %+v", r)
	}
	if r.Specification.Revision != PlacementDecisionSpecRevision || r.Suite.CatalogDigest == CatalogDigest() {
		t.Fatalf("report is pinned to the ClusterProfile specification: %+v", r.Specification)
	}
	names := make([]string, 0, len(r.Environment.ObservedDecisions))
	for _, d := range r.Environment.ObservedDecisions {
		names = append(names, d.Name)
	}
	if !slices.Equal(names, []string{"app-0", "app-1"}) {
		t.Fatalf("observed decisions %v, want the scheduler's slices sorted by name", names)
	}
	if err = ValidateReport(r, true); err != nil {
		t.Fatal(err)
	}
	assertReadOnly(t, k, c)

	r.Environment.ObservedDecisions = nil
	if err = ValidateReport(r, true); err == nil {
		t.Fatal("submission without observed decisions was accepted")
	}
}

func TestUnitSchedulerSelectsWholeDecisionRevision(t *testing.T) {
	for _, tc := range []struct {
		name      string
		scheduler string
		index     int
		target    string
		check     string
		want      Outcome
	}{
		{"unnamed first slice", "", 0, "a", CheckDecisionIndexOrdering, Passed},
		{"other scheduler in selected revision", testOther, 1, "b", CheckDecisionKeyCorrelation, Passed},
		{"unnamed middle slice", "", 1, "b", CheckSchedulerNamePresence, NotSupported},
		{"unnamed last slice", "", 2, "missing", CheckReferenceResolution, Failed},
		{"other scheduler missing reference", testOther, 2, "missing", CheckReferenceResolution, Failed},
		{"another scheduler name", testOther, 2, "a", CheckReferenceUniqueness, Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := []*cp.PlacementDecision{decisionSlice(0, "a"), decisionSlice(1, "b"), decisionSlice(2)}
			parts[tc.index] = decisionSlice(tc.index, tc.target)
			parts[tc.index].SchedulerName = tc.scheduler
			other := sampleDecision("unrelated", testOther)
			other.Labels = map[string]string{cp.DecisionKeyLabel: "app", decisionRevisionLabel: "other"}
			o, _, _ := decisionOptions(t, parts[2], other, parts[1], parts[0], sampleDecision("plain", ""))
			o.SupportedFeatures = []string{OrderedDecisionSlices}
			r, err := Run(context.Background(), o)
			if got := findResult(t, r, tc.check); got.Outcome != tc.want || (err != nil) != (tc.want == Failed) {
				t.Fatalf("check=%+v, result=%s err=%v", got, r.Result, err)
			}
			if got := r.Environment.ObservedDecisions; len(got) != 3 || got[0].Name != "app-0" || got[2].Name != "app-2" {
				t.Fatalf("unexpected observed slices: %+v", got)
			}
			if tc.scheduler == testOther {
				if tc.want == Failed && !strings.Contains(findResult(t, r, tc.check).Message, testOther) {
					t.Error("reference failure omitted the other scheduler")
				}
				got := findResult(t, r, CheckSchedulerNamePresence)
				if got.Outcome != Passed || !strings.Contains(got.Message, testOther) ||
					!strings.Contains(got.Message, parts[tc.index].Name) {
					t.Fatalf("expected a reported name on the other scheduler's slice: %+v", got)
				}
			}
		})
	}
}

func TestUnitReferenceDiagnosticsNameEachSchedulerOncePerSlice(t *testing.T) {
	other := decisionSlice(1, "a", "a", "absent", "missing")
	other.SchedulerName = testOther
	o, _, _ := decisionOptions(t, decisionSlice(0, "a"), other)
	r, _ := Run(t.Context(), o)
	for _, id := range []string{CheckReferenceResolution, CheckReferenceUniqueness} {
		msg := findResult(t, r, id).Message
		if !strings.Contains(msg, other.Name) || strings.Count(msg, testOther) != 1 {
			t.Errorf("%s should identify the other scheduler once: %s", id, msg)
		}
	}
}

func TestUnitInvalidReferenceFailsEvenWhenListingIsDenied(t *testing.T) {
	first, other := decisionSlice(0, "a"), decisionSlice(1, "b", "BAD", "", "BAD")
	other.SchedulerName = ""
	other.Decisions[0].ClusterProfileRef.Namespace = "bad/ns"
	other.Decisions[3].ClusterProfileRef.Namespace = testOther
	o, _, c := decisionOptions(t, first, other)
	denyProfileList(c)
	r, _ := Run(t.Context(), o)
	got := findResult(t, r, CheckReferenceResolution)
	if got.Outcome != Failed || r.Result != Failure {
		t.Fatalf("invalid references must fail: %+v, result=%s", got, r.Result)
	}
	for _, want := range []string{other.Name, "bad/ns", "BAD", `name ""`, "denied"} {
		if !strings.Contains(got.Message, want) {
			t.Errorf("missing %q in %s", want, got.Message)
		}
	}
	for _, a := range c.Actions() {
		if a.GetResource().Resource == testProfileResource && a.GetNamespace() != testInventory {
			t.Errorf("listed namespace %q for an invalid reference", a.GetNamespace())
		}
	}
}

func TestUnitReferenceListFailureIdentifiesAffectedSlice(t *testing.T) {
	other := decisionSlice(1, "a", "b")
	other.SchedulerName = testOther
	o, _, c := decisionOptions(t, decisionSlice(0), other)
	o.RunMode, o.TestFilter = Development, CheckReferenceResolution
	denyProfileList(c)
	r, _ := Run(t.Context(), o)
	got := findResult(t, r, CheckReferenceResolution)
	if got.Outcome != Unknown || !strings.Contains(got.Message, "denied") ||
		!strings.Contains(got.Message, testInventory) || strings.Contains(got.Message, "app-0") ||
		strings.Count(got.Message, other.Name) != 1 || strings.Count(got.Message, testOther) != 1 {
		t.Fatalf("list error must identify only the affected slice and publisher: %+v", got)
	}
}

func TestUnitDuplicateReferencesIdentifyTheirOwnSlices(t *testing.T) {
	o, _, _ := decisionOptions(t,
		decisionSlice(0, "a"), decisionSlice(1, "a"), decisionSlice(2, "b"), decisionSlice(3, "b"))
	r, _ := Run(t.Context(), o)
	message := findResult(t, r, CheckReferenceUniqueness).Message
	if !strings.Contains(message, "inventory/a more than once (decisions/app-0, decisions/app-1)") ||
		!strings.Contains(message, "inventory/b more than once (decisions/app-2, decisions/app-3)") {
		t.Fatalf("lost which slices duplicate each profile: %s", message)
	}
}

func TestUnitSliceDiagnosticsIdentifyOtherScheduler(t *testing.T) {
	other := decisionSlice(1, "b")
	other.SchedulerName = testOther
	other.Labels[cp.DecisionIndexLabel] = "0"
	delete(other.Labels, cp.PlacementKeyLabel)
	other.Decisions[0].Reason = ""
	// An inconsistent placement key must not hide the missing one.
	mixed := decisionSlice(2)
	mixed.Labels[cp.PlacementKeyLabel] = "different"
	o, _, _ := decisionOptions(t, decisionSlice(0, "a"), other, mixed)
	r, _ := Run(t.Context(), o)
	keys := findResult(t, r, CheckPlacementKeyPresence)
	if keys.Outcome != Failed || !strings.Contains(keys.Message, mixed.Name) {
		t.Fatalf("missing key hid an inconsistent key: %+v", keys)
	}
	for _, id := range []string{
		CheckDecisionIndexOrdering, CheckPlacementKeyPresence, CheckSliceNameMatchesIndex, CheckDecisionReasonPresence,
	} {
		msg := findResult(t, r, id).Message
		if !strings.Contains(msg, other.Name) || !strings.Contains(msg, testOther) {
			t.Errorf("%s omitted the publishing scheduler or slice: %s", id, msg)
		}
	}
}

func TestUnitSchedulerFilterReportsUnattributedSlices(t *testing.T) {
	unowned := decisionSlice(1, "missing")
	unowned.SchedulerName = ""
	delete(unowned.Labels, cp.DecisionKeyLabel)
	blank := decisionSlice(2, "missing")
	blank.SchedulerName = "  "
	delete(blank.Labels, cp.DecisionKeyLabel)
	o, _, _ := decisionOptions(t, decisionSlice(0, "a"), unowned, blank)
	r, err := Run(context.Background(), o)
	got := findResult(t, r, CheckDecisionKeyCorrelation)
	if err == nil || r.Result != Partial || got.Outcome != Skipped || !strings.Contains(got.Message, "decisions/app-1") ||
		len(r.Environment.ObservedDecisions) != 1 {
		t.Fatalf("filtered key check=%+v, err=%v", got, err)
	}
	if refs := findResult(t, r, CheckReferenceResolution); refs.Outcome != Passed {
		t.Fatalf("excluded slices changed the reference check: %+v", refs)
	}
	o.SchedulerName = "absent"
	r, _ = Run(context.Background(), o)
	if names := findResult(t, r, CheckSchedulerNamePresence); !strings.Contains(names.Message, "Excluded 2") {
		t.Fatalf("excluded counts missing without a matching scheduler: %+v", names)
	}
	got = findResult(t, r, CheckDecisionKeyCorrelation)
	if got.Outcome != Unknown || !strings.Contains(got.Message, "decisions/app-1") ||
		!strings.Contains(got.Message, "decisions/app-2") {
		t.Fatalf("missing diagnostic when no slices match: %+v", got)
	}
	o.SchedulerName = ""
	r, _ = Run(context.Background(), o)
	if got := findResult(t, r, CheckDecisionKeyCorrelation); got.Outcome != Failed {
		t.Fatalf("unfiltered key check=%+v", got)
	}
	unowned.SchedulerName = testOther
	o, _, _ = decisionOptions(t, decisionSlice(0, "a"), unowned)
	if r, err := Run(context.Background(), o); err != nil || r.Result != Success {
		t.Fatalf("a known different scheduler affected the selected decision: %s, %v", r.Result, err)
	}
}

func TestUnitSchedulerFilterCountsUnrelatedSlicesWithoutListingNames(t *testing.T) {
	single := sampleDecision("single", "")
	first := decisionSlice(0, "missing")
	delete(first.Labels, cp.DecisionKeyLabel)
	first.SchedulerName = ""
	unrelated := namedDecisionSlice("other-0", 0, "missing")
	unrelated.SchedulerName = ""
	unrelated.Labels[cp.DecisionKeyLabel] = testOther
	o, _, _ := decisionOptions(t, sampleDecision("selected", testScheduler), single, first, unrelated)
	r, err := Run(context.Background(), o)
	scheduler := findResult(t, r, CheckSchedulerNamePresence)
	if scheduler.Outcome != Passed || !strings.Contains(scheduler.Message, "Excluded 3") {
		t.Fatalf("scheduler check omitted excluded slices: %+v", scheduler)
	}
	key := findResult(t, r, CheckDecisionKeyCorrelation)
	if err != nil || key.Outcome != Passed || !strings.Contains(key.Message, "Excluded 3") ||
		strings.Contains(key.Message, "decisions/") || len(r.Environment.ObservedDecisions) != 1 {
		t.Fatalf("unexpected exclusions or selection: %+v, %v", key, err)
	}
}

func TestUnitSchedulerFilterPreservesIndexEvidenceAcrossRevisions(t *testing.T) {
	first, middle, last := decisionSlice(0, "a"), decisionSlice(1, "missing"), decisionSlice(2, "b")
	first.Labels[decisionRevisionLabel], last.Labels[decisionRevisionLabel] = "r1", "r1"
	middle.Labels[decisionRevisionLabel] = "r2"
	middle.SchedulerName, last.SchedulerName = "", ""
	// A later index in an unselected revision must not impose additional requirements.
	extra := decisionSlice(6, "missing")
	extra.Labels[decisionRevisionLabel], extra.SchedulerName = "r3", testOther
	o, _, _ := decisionOptions(t, first, middle, last, extra)
	o.SupportedFeatures = []string{OrderedDecisionSlices}
	r, _ := Run(context.Background(), o)
	key := findResult(t, r, CheckDecisionKeyCorrelation)
	if key.Outcome != Passed || !strings.Contains(key.Message, "decisions/app-1") ||
		strings.Contains(key.Message, "decisions/app-6") {
		t.Errorf("expected only the unnamed revision in the key diagnostic: %+v", key)
	}
	if got := findResult(t, r, CheckDecisionIndexOrdering); got.Outcome != Skipped || r.Result != Partial {
		t.Errorf("rolling update treated as a gap: %+v, result=%s", got, r.Result)
	}
	got := findResult(t, r, CheckReferenceResolution)
	if got.Outcome != Passed || len(r.Environment.ObservedDecisions) != 2 {
		t.Errorf("observed references outside the selected revision: %+v", got)
	}
}

func TestUnitSchedulerFilterRejectsIndexFromAnotherSchedulerRevision(t *testing.T) {
	first, middle, last := decisionSlice(0, "a"), decisionSlice(1, "missing"), decisionSlice(2, "b")
	first.Labels[decisionRevisionLabel], last.Labels[decisionRevisionLabel] = "r1", "r1"
	middle.Labels[decisionRevisionLabel], middle.SchedulerName = "r2", testOther
	o, _, _ := decisionOptions(t, first, middle, last)
	r, _ := Run(context.Background(), o)
	if got := findResult(t, r, CheckDecisionKeyCorrelation); got.Outcome != Skipped || r.Result != Partial {
		t.Fatalf("other scheduler filled a gap: %+v, result=%s", got, r.Result)
	}
	o.SupportedFeatures = []string{OrderedDecisionSlices}
	r, _ = Run(context.Background(), o)
	if got := findResult(t, r, CheckDecisionIndexOrdering); got.Outcome != Failed || r.Result != Failure {
		t.Fatalf("missing index 1: %+v, result=%s", got, r.Result)
	}
	if got := findResult(t, r, CheckReferenceResolution); got.Outcome != Passed {
		t.Fatalf("reference from excluded revision: %+v", got)
	}

	// With no filter the other revision is visible, including its dangling reference.
	o.SchedulerName = ""
	r, _ = Run(context.Background(), o)
	if findResult(t, r, CheckDecisionKeyCorrelation).Outcome != Passed ||
		findResult(t, r, CheckDecisionIndexOrdering).Outcome != Skipped ||
		findResult(t, r, CheckReferenceResolution).Outcome != Failed {
		t.Fatal("unfiltered run did not observe both revisions")
	}
}

func TestUnitSchedulerFilterKeepsUnnamedSlicesWithTheirRevision(t *testing.T) {
	first, last := decisionSlice(0, "a"), decisionSlice(2, "b")
	first.Labels[decisionRevisionLabel], last.Labels[decisionRevisionLabel] = "r1", "r1"
	other, middle := decisionSlice(0, "missing"), decisionSlice(1, "missing")
	other.Name, other.SchedulerName, middle.SchedulerName = "old-0", testOther, ""
	other.Labels[decisionRevisionLabel], middle.Labels[decisionRevisionLabel] = "r2", "r2"

	o, _, _ := decisionOptions(t, first, last, other, middle)
	o.SupportedFeatures = []string{OrderedDecisionSlices}
	r, _ := Run(context.Background(), o)
	if findResult(t, r, CheckDecisionKeyCorrelation).Outcome != Skipped ||
		findResult(t, r, CheckDecisionIndexOrdering).Outcome != Failed ||
		findResult(t, r, CheckReferenceResolution).Outcome != Passed {
		t.Fatal("an unnamed slice from another scheduler's revision affected the selection")
	}
}

func TestUnitSliceDiagnosticsKeepGapsAlongsideViolations(t *testing.T) {
	first, second := namedDecisionSlice("orphan-0", 0), namedDecisionSlice("orphan-1", 1)
	delete(first.Labels, cp.DecisionKeyLabel)
	delete(second.Labels, cp.DecisionKeyLabel)
	moving := namedDecisionSlice("moving-1", 1)
	moving.Labels[decisionRevisionLabel] = "earlier"
	current := namedDecisionSlice("moving-0", 0)
	moving.Labels[cp.DecisionKeyLabel], current.Labels[cp.DecisionKeyLabel] = "moving", "moving"
	o, _, _ := decisionOptions(t, first, second, moving, current, decisionSlice(0), namedDecisionSlice("bad", 2))
	r, _ := Run(t.Context(), o)
	for _, tc := range []struct {
		id           string
		want         Outcome
		problem, gap string
	}{
		{CheckDecisionKeyCorrelation, Failed, "has no decision-key", "Cannot verify index 1"},
		{CheckDecisionIndexOrdering, Failed, "decision-index 1 is missing", "index 0 is visible only in another revision"},
		{CheckSliceNameMatchesIndex, NotSupported, "bad", "orphan-1"},
	} {
		got := findResult(t, r, tc.id)
		if got.Outcome != tc.want || !strings.Contains(got.Message, tc.problem) || !strings.Contains(got.Message, tc.gap) {
			t.Errorf("%s: got %s, %q", tc.id, got.Outcome, got.Message)
		}
	}
}

func TestUnitOrderingDistinguishesMixedGapsWithinARevision(t *testing.T) {
	for _, tc := range []struct {
		other, missing int
	}{
		{1, 3}, // Another revision explains the first gap.
		{3, 1}, // The first gap is missing from every revision.
		{5, 1}, // Later indexes do not explain gaps before the last slice.
	} {
		other := decisionSlice(tc.other)
		other.SchedulerName = ""
		other.Labels[decisionRevisionLabel] = testOther
		o, _, _ := decisionOptions(t, decisionSlice(0), decisionSlice(2), decisionSlice(4), other)
		r, _ := Run(t.Context(), o)
		got := findResult(t, r, CheckDecisionIndexOrdering)
		missing := "decision-index " + strconv.Itoa(tc.missing) + " is missing"
		explained := "index " + strconv.Itoa(tc.other) + " is visible only in another revision"
		if got.Outcome != Failed || !strings.Contains(got.Message, missing) ||
			strings.Contains(got.Message, explained) != (tc.other < 4) {
			t.Errorf("other index %d: %s, %s", tc.other, got.Outcome, got.Message)
		}
	}
}

func TestUnitDecisionKeyMissingOnFirstSlice(t *testing.T) {
	first := decisionSlice(0, "a")
	delete(first.Labels, cp.DecisionKeyLabel)
	o, _, _ := decisionOptions(t, first, decisionSlice(1, "b"))
	r, err := Run(context.Background(), o)
	if err == nil || r.Result != Partial {
		t.Fatalf("unverified correlation: result=%s err=%v", r.Result, err)
	}
	check := findResult(t, r, CheckDecisionKeyCorrelation)
	if check.Outcome != Skipped || !strings.Contains(check.Message, `decision-key "app"`) {
		t.Fatalf("unverified key not identified: %+v", check)
	}
	if err := ValidateReport(r, true); err != nil {
		t.Fatal(err)
	}
}

func TestUnitDecisionKeyCorrelation(t *testing.T) {
	slice := func(name, key, index, revision string) *cp.PlacementDecision {
		d := sampleDecision(name, testScheduler)
		d.Decisions = []cp.ClusterDecision{}
		d.Labels = map[string]string{}
		if key != "" {
			d.Labels[cp.DecisionKeyLabel] = key
		}
		if index != "" {
			d.Labels[cp.DecisionIndexLabel] = index
		}
		if revision != "" {
			d.Labels[decisionRevisionLabel] = revision
		}
		return d
	}
	first := slice("job-0", "job", "", "")
	unkeyed := slice("job-1", "", "", "")
	unkeyedFirst := slice("job-0", "", "", "")
	otherKey := slice("job-1", "other", "", "")
	emptyKey := slice("job-1", "", "", "")
	emptyKey.Labels[cp.DecisionKeyLabel] = ""
	// Names never decide the key check, so every case runs with and without the naming claim.
	for _, tc := range []struct {
		name    string
		slices  []runtime.Object
		outcome Outcome
		result  Result
		message string
	}{
		{"names do not stand in for missing keys", []runtime.Object{unkeyedFirst, unkeyed}, Passed, Success, ""},
		{"an unindexed slice without a key is not tied to a keyed one",
			[]runtime.Object{first, unkeyed}, Passed, Success, ""},
		{"an unindexed slice with an empty key is not tied to a keyed one",
			[]runtime.Object{first, emptyKey}, Passed, Success, ""},
		{"similar names alone do not correlate independent decisions",
			[]runtime.Object{first, otherKey}, Passed, Success, ""},
		{"one slice needs no key or index", []runtime.Object{unkeyedFirst}, Passed, Success, ""},
		{"same base in separate revisions",
			[]runtime.Object{slice("job-0", "before", "", "old"), slice("job-1", "after", "", "new")}, Passed, Success, ""},
		{"a middle index could belong to a different decision", []runtime.Object{
			slice("job-0", "job", "0", ""), slice("job-2", "job", "2", ""),
			slice("job-1", "other", "1", ""), slice("other-0", "other", "0", ""),
		}, Skipped, Partial, "index 1"},
		{"names do not hide a gap", []runtime.Object{
			first, otherKey, slice("pending-2", "pending", "2", ""),
		}, Skipped, Partial, "index 0"},
		{"a shared key spans a revision change", []runtime.Object{
			slice("job-0", "job", "0", "new"), slice("job-1", "job", "1", "old"),
		}, Passed, Success, ""},
		{"an unindexed slice cannot account for a missing index", []runtime.Object{
			slice("job-0", "job", "0", ""), slice("job-2", "job", "2", ""), slice("job-3", "job", "", ""),
		}, Skipped, Partial, "index 1"},
		{"names without index labels impose no ordering", []runtime.Object{
			slice("job-3", "job", "", ""), slice("job-5", "job", "", ""),
		}, Passed, Success, ""},
	} {
		for _, claimed := range []bool{false, true} {
			t.Run(tc.name+"/naming claimed="+strconv.FormatBool(claimed), func(t *testing.T) {
				o, _, _ := decisionOptions(t, tc.slices...)
				if claimed {
					o.SupportedFeatures = []string{DeterministicSliceNames}
				}
				r, err := Run(context.Background(), o)
				check := findResult(t, r, CheckDecisionKeyCorrelation)
				if check.Outcome != tc.outcome || !strings.Contains(check.Message, tc.message) {
					t.Fatalf("key check=%+v", check)
				}
				if !claimed && (r.Result != tc.result || (err == nil) != (tc.result == Success)) {
					t.Fatalf("result=%s, err=%v", r.Result, err)
				}
			})
		}
	}
}

func TestUnitPlacementDecisionRevisions(t *testing.T) {
	makeSlice := func(revision string, index int) *cp.PlacementDecision {
		d := namedDecisionSlice(revision+"-"+strconv.Itoa(index), index, "a")
		d.Labels[decisionRevisionLabel] = revision
		return d
	}
	for _, tc := range []struct {
		name   string
		slices []runtime.Object
		want   Result
	}{
		{"shared target across single-slice revisions", []runtime.Object{makeSlice("old", 0), makeSlice("new", 0)}, Partial},
		{"duplicate target within revision", []runtime.Object{makeSlice("new", 0), makeSlice("new", 1)}, Failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, _, _ := decisionOptions(t, tc.slices...)
			o.SupportedFeatures = []string{OrderedDecisionSlices, DeterministicSliceNames}
			r, _ := Run(context.Background(), o)
			if r.Result != tc.want {
				t.Fatalf("result %s, want %s: %+v", r.Result, tc.want, r.Profiles[0].Tests)
			}
			if tc.want == Failure && findResult(t, r, CheckReferenceUniqueness).Outcome != Failed {
				t.Fatal("duplicate in the same revision was not reported")
			}
			if tc.want == Partial && findResult(t, r, CheckReferenceUniqueness).Outcome != Passed {
				t.Fatal("shared target across revisions was reported as a duplicate")
			}
		})
	}
}

func TestUnitOrderedSlicesNeedMultiSliceEvidence(t *testing.T) {
	first, second := decisionSlice(0, "a"), decisionSlice(1, "b")
	first.Labels[decisionRevisionLabel] = "old"
	second.Labels[decisionRevisionLabel] = "new"
	for _, tc := range []struct {
		name    string
		objects []runtime.Object
		request bool
		order   Outcome
		result  Result
	}{
		{"one slice", []runtime.Object{first}, true, Skipped, Partial},
		{"one slice without a claim", []runtime.Object{first}, false, Skipped, Success},
		{"rolling revision", []runtime.Object{first, second}, true, Skipped, Partial},
		{"gap across all revisions", []runtime.Object{first, decisionSlice(2, "b")}, true, Failed, Failure},
		{"complete ordered revision", []runtime.Object{decisionSlice(0, "a"), decisionSlice(1, "b")}, true, Passed, Success},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, _, _ := decisionOptions(t, tc.objects...)
			if tc.request {
				o.SupportedFeatures = []string{OrderedDecisionSlices}
			}
			r, _ := Run(context.Background(), o)
			if got := findResult(t, r, CheckDecisionIndexOrdering); got.Outcome != tc.order || r.Result != tc.result {
				t.Fatalf("ordering=%+v, result=%s", got, r.Result)
			}
		})
	}
}

func TestUnitNamingClaimDoesNotChangeOtherChecks(t *testing.T) {
	for _, tc := range []struct {
		secondKey string
		keyCheck  Outcome
	}{{"other", Skipped}, {"", Failed}} {
		t.Run("second-key="+tc.secondKey, func(t *testing.T) {
			outcomes := func(features ...string) map[string]TestResult {
				first, second := decisionSlice(0, "a"), decisionSlice(1, "a")
				second.Labels[cp.DecisionKeyLabel] = tc.secondKey
				second.Labels[cp.PlacementKeyLabel] = "other-workload"
				o, _, _ := decisionOptions(t, first, second)
				o.SupportedFeatures = features
				r, _ := Run(context.Background(), o)
				got := map[string]TestResult{}
				for _, test := range r.Profiles[0].Tests {
					got[test.ID] = test
				}
				return got
			}
			unclaimed := outcomes(OrderedDecisionSlices, WorkloadScopedDecisions)
			claimed := outcomes(OrderedDecisionSlices, WorkloadScopedDecisions, DeterministicSliceNames)
			for id, want := range unclaimed {
				if id != CheckSliceNameMatchesIndex && claimed[id] != want {
					t.Errorf("%s changed with the naming claim: %+v, want %+v", id, claimed[id], want)
				}
			}
			if got := unclaimed[CheckDecisionKeyCorrelation]; got.Outcome != tc.keyCheck {
				t.Errorf("key check = %+v, want %s", got, tc.keyCheck)
			}
		})
	}
}

func TestUnitWorkloadScopedDecisionsCanCoexistWithReusableDecisions(t *testing.T) {
	for _, tc := range []struct {
		secondKey  string
		emptyLabel bool
		outcome    Outcome
		result     Result
	}{
		{"reusable", false, Passed, Success},
		{"app", false, NotSupported, Failure},
		{"empty-label", true, NotSupported, Failure},
	} {
		t.Run(tc.secondKey, func(t *testing.T) {
			workload, other := decisionSlice(0, "a"), decisionSlice(1, "b")
			other.Labels[cp.DecisionKeyLabel] = tc.secondKey
			delete(other.Labels, cp.PlacementKeyLabel)
			if tc.emptyLabel {
				other.Labels[cp.PlacementKeyLabel] = ""
			}
			delete(other.Labels, cp.DecisionIndexLabel)
			o, _, _ := decisionOptions(t, workload, other)
			o.SupportedFeatures = []string{WorkloadScopedDecisions}
			r, _ := Run(context.Background(), o)
			if got := findResult(t, r, CheckPlacementKeyPresence); got.Outcome != tc.outcome || r.Result != tc.result {
				t.Fatalf("placement key=%+v, result=%s", got, r.Result)
			}
		})
	}
}

func TestUnitSharedNameBaseDoesNotConnectDecisions(t *testing.T) {
	first := namedDecisionSlice("alpha-0", 0, "a")
	second, link := namedDecisionSlice("beta-0", 0, "a"), namedDecisionSlice("beta-1", 1, "b")
	second.Labels[cp.DecisionKeyLabel] = "other"
	o, _, _ := decisionOptions(t, first, second, link)
	o.SupportedFeatures = []string{DeterministicSliceNames}
	r, _ := Run(context.Background(), o)
	if got := findResult(t, r, CheckReferenceUniqueness); got.Outcome != Passed {
		t.Fatalf("a shared name base joined two decisions for the uniqueness check: %+v", got)
	}
	// The naming check sees two bases for one decision and two keys for the beta base.
	if got := findResult(t, r, CheckSliceNameMatchesIndex); got.Outcome != NotSupported ||
		!strings.Contains(got.Message, "alpha-0") || !strings.Contains(got.Message, "beta-0") ||
		!strings.Contains(got.Message, `base "beta" is shared`) || strings.Contains(got.Message, `base "alpha" is shared`) {
		t.Fatalf("naming check misidentified the shared base: %+v", got)
	}
}

func TestUnitSliceNameBaseSharedByDifferentDecisionKeys(t *testing.T) {
	for _, tc := range []struct {
		name           string
		secondRevision string
		claimNames     bool
		names          Outcome
		result         Result
	}{
		{"claimed", "old", true, NotSupported, Failure},
		{"unclaimed", "old", false, NotSupported, Success},
		{"different revisions", "new", true, Passed, Success},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, second := decisionSlice(0, "a"), decisionSlice(1, "a")
			first.Labels = map[string]string{cp.DecisionKeyLabel: "east", decisionRevisionLabel: "old"}
			second.Labels = map[string]string{cp.DecisionKeyLabel: "west", decisionRevisionLabel: tc.secondRevision}
			o, _, _ := decisionOptions(t, first, second)
			if tc.claimNames {
				o.SupportedFeatures = []string{DeterministicSliceNames}
			}
			r, err := Run(context.Background(), o)
			for _, id := range []string{CheckDecisionKeyCorrelation, CheckReferenceUniqueness} {
				if got := findResult(t, r, id); got.Outcome != Passed {
					t.Errorf("independent decisions failed %s: %+v", id, got)
				}
			}
			names := findResult(t, r, CheckSliceNameMatchesIndex)
			if names.Outcome != tc.names || r.Result != tc.result || (err == nil) != (tc.result == Success) {
				t.Fatalf("name check=%+v, result=%s, err=%v", names, r.Result, err)
			}
		})
	}
}

func TestUnitSchedulerFilterPreservesNameConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, key, scheduler string
		want                 Outcome
	}{
		{"different scheduler", "other", testOther, NotSupported},
		{"unknown owner", "", "", Skipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected, sibling := decisionSlice(0, "a"), decisionSlice(1, "missing")
			sibling.SchedulerName = tc.scheduler
			sibling.Labels[cp.DecisionKeyLabel] = tc.key
			sibling.Labels[cp.DecisionIndexLabel] = "7" // outside the selection, only the shared base matters
			unrelated := namedDecisionSlice("unrelated-0", 1, "missing")
			unrelated.Labels[cp.DecisionKeyLabel] = "unrelated"
			unrelated.SchedulerName = testOther
			o, _, _ := decisionOptions(t, selected, sibling, unrelated)
			o.SupportedFeatures = []string{DeterministicSliceNames}
			r, _ := Run(context.Background(), o)
			if got := findResult(t, r, CheckSliceNameMatchesIndex); got.Outcome != tc.want ||
				strings.Contains(got.Message, unrelated.Name) || strings.Contains(got.Message, "decision-index 7") {
				t.Errorf("name check=%+v, want %s", got, tc.want)
			}
			if got := findResult(t, r, CheckReferenceResolution); got.Outcome != Passed ||
				len(r.Environment.ObservedDecisions) != 1 {
				t.Fatalf("name grouping changed the selected references: %+v", got)
			}
		})
	}
}

func TestUnitNamingConflictsDoNotRepeatTheFirstPublisher(t *testing.T) {
	for _, names := range [][]string{{"a-0", "b-1", "c-2"}, {"a-0", "a-00", "a-000"}} {
		first := namedDecisionSlice(names[0], 0, "a")
		first.SchedulerName = testOther
		o, _, _ := decisionOptions(t, first, namedDecisionSlice(names[1], 1), namedDecisionSlice(names[2], 2))
		r, _ := Run(t.Context(), o)
		message := findResult(t, r, CheckSliceNameMatchesIndex).Message
		if strings.Count(message, testOther) != 1 || !strings.Contains(message, names[2]) {
			t.Errorf("expected one mention of the first publisher for %v: %s", names, message)
		}
	}
}

func TestUnitSchedulerFilterDetectsAliasedNamesAndListsConflictingKeys(t *testing.T) {
	first := decisionSlice(0, "a")
	alias := sampleDecision("app-00", "")
	o, _, _ := decisionOptions(t, first, alias)
	o.SupportedFeatures = []string{DeterministicSliceNames}
	r, _ := Run(context.Background(), o)
	if got := findResult(t, r, CheckSliceNameMatchesIndex); got.Outcome != NotSupported ||
		!strings.Contains(got.Message, "name index 0") || r.Result != Failure {
		t.Errorf("ambiguous index was not reported: %+v", got)
	}

	second, third := decisionSlice(1), decisionSlice(2)
	second.Labels[cp.DecisionKeyLabel], third.Labels[cp.DecisionKeyLabel] = "east", "west"
	second.SchedulerName, third.SchedulerName = testOther, testOther
	o, _, _ = decisionOptions(t, first, second, third, sampleDecision("app-3", ""))
	r, _ = Run(context.Background(), o)
	got := findResult(t, r, CheckSliceNameMatchesIndex)
	if got.Outcome != NotSupported {
		t.Fatalf("missing key hid a confirmed naming conflict: %+v", got)
	}
	for _, value := range []string{"app-0", "app-1", "app-2", "east", "west", "Missing decision-key", "app-3"} {
		if !strings.Contains(got.Message, value) {
			t.Errorf("shared base diagnostic missing %q: %+v", value, got)
		}
	}
}

func TestUnitUnkeyedSliceDoesNotTurnPlacementMismatchIntoNameConflict(t *testing.T) {
	first, second := decisionSlice(0, "a"), decisionSlice(1, "b")
	second.Labels[cp.PlacementKeyLabel] = "other"
	o, _, _ := decisionOptions(t, first, second, sampleDecision("app-2", testScheduler))
	o.SupportedFeatures = []string{DeterministicSliceNames}
	r, _ := Run(context.Background(), o)
	if names := findResult(t, r, CheckSliceNameMatchesIndex); names.Outcome != Skipped || r.Result != Partial {
		t.Fatalf("a missing key should leave naming unverified: %+v, result=%s", names, r.Result)
	}
	if got := findResult(t, r, CheckPlacementKeyPresence); got.Outcome != Failed {
		t.Fatalf("placement mismatch went undetected: %+v", got)
	}
}

func TestUnitNamingWithMissingDecisionKeys(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		firstKey, secondPlacement string
		want                      Outcome
		result                    Result
	}{
		{"one missing key", "app", "app", Skipped, Partial},
		{"both missing keys", "", "app", Skipped, Partial},
		{"separate workloads", "app", "other", NotSupported, Failure},
		{"unkeyed workloads", "", "other", NotSupported, Failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := decisionSlice(0, "a"), decisionSlice(1, "a")
			delete(a.Labels, cp.DecisionIndexLabel)
			delete(b.Labels, cp.DecisionIndexLabel)
			a.Labels[cp.DecisionKeyLabel] = tc.firstKey
			delete(b.Labels, cp.DecisionKeyLabel)
			b.Labels[cp.PlacementKeyLabel] = tc.secondPlacement
			o, _, _ := decisionOptions(t, a, b)
			o.SupportedFeatures = []string{DeterministicSliceNames, WorkloadScopedDecisions}
			r, _ := Run(context.Background(), o)
			if got := findResult(t, r, CheckSliceNameMatchesIndex); got.Outcome != tc.want || r.Result != tc.result {
				t.Fatalf("name check=%+v, result=%s", got, r.Result)
			} else if got.Outcome == Skipped && !strings.Contains(got.Message, "decisions/app-1") {
				t.Fatalf("missing key not attributed to its slice: %+v", got)
			}
			for _, id := range []string{CheckDecisionKeyCorrelation, CheckReferenceUniqueness, CheckPlacementKeyPresence} {
				if got := findResult(t, r, id); got.Outcome != Passed {
					t.Errorf("name grouping affected %s: %+v", id, got)
				}
			}
		})
	}
}

func TestUnitPlainNamesAloneLeaveSliceNamingUnverified(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features []string
		result   Result
	}{
		{"claimed", []string{DeterministicSliceNames}, Partial},
		{"unclaimed", nil, Success},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, _, _ := decisionOptions(t, sampleDecision("job", testScheduler), sampleDecision("app-last", testScheduler))
			o.SupportedFeatures = tc.features
			r, err := Run(context.Background(), o)
			names := findResult(t, r, CheckSliceNameMatchesIndex)
			if names.Outcome != Skipped || r.Result != tc.result || (err == nil) != (tc.result == Success) {
				t.Fatalf("name check=%+v, result=%s, err=%v", names, r.Result, err)
			}
		})
	}
}

func TestUnitZeroPaddedSliceIndexes(t *testing.T) {
	for _, labeled := range []bool{false, true} {
		t.Run("index-label="+strconv.FormatBool(labeled), func(t *testing.T) {
			first, second := namedDecisionSlice("job-000", 0, "a"), namedDecisionSlice("job-001", 1, "b")
			features := []string{DeterministicSliceNames}
			if labeled {
				first.Labels[cp.DecisionIndexLabel] = "00"
				features = append(features, OrderedDecisionSlices)
			} else {
				delete(first.Labels, cp.DecisionIndexLabel)
				delete(second.Labels, cp.DecisionIndexLabel)
			}
			o, _, _ := decisionOptions(t, first, second)
			o.SupportedFeatures = features
			r, err := Run(context.Background(), o)
			if got := findResult(t, r, CheckSliceNameMatchesIndex); got.Outcome != Passed || r.Result != Success || err != nil {
				t.Fatalf("name check=%+v, result=%s, err=%v", got, r.Result, err)
			}
		})
	}
}

func TestUnitSliceNamesIdentifyDistinctPositions(t *testing.T) {
	first, alias := namedDecisionSlice("job-0", 0, "a"), namedDecisionSlice("job-00", 0, "b")
	delete(first.Labels, cp.DecisionIndexLabel)
	delete(alias.Labels, cp.DecisionIndexLabel)
	for _, tc := range []struct {
		revision string
		outcome  Outcome
		result   Result
	}{
		{"old", NotSupported, Failure},
		{"new", Passed, Success},
	} {
		t.Run(tc.revision, func(t *testing.T) {
			first.Labels[decisionRevisionLabel] = "old"
			alias.Labels[decisionRevisionLabel] = tc.revision
			o, _, _ := decisionOptions(t, first, alias)
			o.SupportedFeatures = []string{DeterministicSliceNames}
			r, _ := Run(context.Background(), o)
			names := findResult(t, r, CheckSliceNameMatchesIndex)
			if names.Outcome != tc.outcome || r.Result != tc.result {
				t.Fatalf("names=%+v, result=%s", names, r.Result)
			}
		})
	}
}

func TestUnitUnimplementedPlacementDecisionCheck(t *testing.T) {
	o, _, _ := decisionOptions(t, decisionSlice(0, "a"))
	check, err := observePlacementDecisions(context.Background(), o, &ConformanceReport{})
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{ScopeDecision, ScopeAPI} {
		req := Requirement{ID: "UnimplementedCheck", Scope: scope}
		if result := check(req); result.Outcome != Unknown {
			t.Errorf("unimplemented %s check returned %s", scope, result.Outcome)
		}
	}
}

func TestUnitPlacementDecisionSetup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		change        func(*Options, *kubefake.Clientset)
		id            string
		out           Outcome
		errorContains string
	}{
		{"missing decision namespace", func(o *Options, k *kubefake.Clientset) {
			o.DecisionNamespace = ""
		}, CheckPlacementDecisionAPIAvailability, Unknown, "decision-namespace is required"},
		{"ClusterProfile feature claimed", func(o *Options, k *kubefake.Clientset) {
			o.SupportedFeatures = []string{Joined}
		}, CheckPlacementDecisionAPIAvailability, Unknown, `"Joined" is not offered by the selected profiles`},
		{"API not served", func(o *Options, k *kubefake.Clientset) {
			k.Resources[0].APIResources = k.Resources[0].APIResources[:1]
		}, CheckPlacementDecisionAPIAvailability, Failed, ""},
		{"cluster scoped API", func(o *Options, k *kubefake.Clientset) {
			k.Resources[0].APIResources[1].Namespaced = false
		}, CheckPlacementDecisionNamespaced, Failed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, k, _ := decisionOptions(t, sampleDecision("d", testScheduler))
			tc.change(&o, k)
			r, err := Run(context.Background(), o)
			if err == nil || !strings.Contains(err.Error(), tc.errorContains) || findResult(t, r, tc.id).Outcome != tc.out {
				t.Fatalf("err=%v check=%+v", err, findResult(t, r, tc.id))
			}
		})
	}
}

func TestUnitRunAllFiltersAcrossProfiles(t *testing.T) {
	o, k, c := decisionOptions(t, sampleDecision("d", testScheduler))
	o.APIs = []string{ClusterProfileAPI, PlacementDecisionAPI}
	o.RunMode, o.ReportPerAPI = Development, true
	o.TestFilter = PlacementDecisionAPI
	o.Namespace = "" // Only the excluded ClusterProfile checks need this option.
	reports, err := RunAll(t.Context(), o)
	if err != nil || len(reports) != 1 || reports[0].Profiles[0].API != PlacementDecisionAPI {
		t.Fatalf("expected only PlacementDecision, got %d reports, err=%v", len(reports), err)
	}

	o.Namespace, o.DecisionNamespace = testInventory, ""
	o.TestFilter = ProducerProfile
	reports, err = RunAll(t.Context(), o)
	if err != nil || len(reports) != 1 || reports[0].Profiles[0].API != ClusterProfileAPI {
		t.Fatalf("expected only ClusterProfile, got %d reports, err=%v", len(reports), err)
	}

	k.ClearActions()
	c.ClearActions()
	o.TestFilter = "NoSuchLabel"
	if _, err = RunAll(t.Context(), o); err == nil || !strings.Contains(err.Error(), "no checks selected") {
		t.Fatalf("expected no checks selected, got %v", err)
	}
	if len(k.Actions()) != 0 || len(c.Actions()) != 0 {
		t.Fatal("observed resources with no matching checks")
	}
}

func TestUnitBothProfilesWritePerAPIReports(t *testing.T) {
	o, _, _ := decisionOptions(t, sampleDecision("d", testScheduler))
	o.APIs = []string{ClusterProfileAPI, PlacementDecisionAPI}
	o.SupportedFeatures = SupportedFeatureNames()
	if _, err := RunAll(context.Background(), o); err == nil ||
		!strings.Contains(err.Error(), "per-api") {
		t.Fatalf("several profiles were written to one report: %v", err)
	}
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("Run observed more than one profile")
	}

	o.ReportPerAPI = true
	reports, err := RunAll(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 2 {
		t.Fatalf("got %d reports, want one per profile", len(reports))
	}
	if got := reports[1].Profiles[0].SupportedFeatures; len(got) != 0 {
		t.Fatalf("ClusterProfile features leaked into the PlacementDecision report: %v", got)
	}
	dir := t.TempDir()
	for _, r := range reports {
		if err = WriteReports(dir, []string{ReportFormatYAML}, true, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"report-clusterprofile.yaml", "report-placementdecision.yaml"} {
		r, err := ReadReport(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err = ValidateReport(r, true); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("report directory has %d files: %v", len(entries), err)
	}
}

func TestUnitReportValidatedAgainstItsOwnProfile(t *testing.T) {
	o, _, _ := decisionOptions(t, sampleDecision("d", testScheduler))
	r, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*ConformanceReport)
	}{
		{"ClusterProfile specification", func(r *ConformanceReport) { r.Specification = clusterProfileProducer.spec }},
		{"ClusterProfile catalog", func(r *ConformanceReport) { r.Suite.CatalogDigest = CatalogDigest() }},
		{"API of another profile", func(r *ConformanceReport) { r.Profiles[0].API = ClusterProfileAPI }},
		{"unknown profile", func(r *ConformanceReport) { r.Profiles[0].Name = "typo" }},
		{"ClusterProfile feature", func(r *ConformanceReport) { r.Profiles[0].SupportedFeatures = []string{Joined} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := r
			changed.Profiles = slices.Clone(r.Profiles)
			tc.change(&changed)
			if err := ValidateReport(changed, false); err == nil {
				t.Fatal("report accepted")
			}
		})
	}
}

func TestUnitPlacementDecisionChecks(t *testing.T) {
	unkeyed := func(d *cp.PlacementDecision) *cp.PlacementDecision {
		delete(d.Labels, cp.DecisionKeyLabel)
		return d
	}
	labeled := func(d *cp.PlacementDecision, key, value string) *cp.PlacementDecision {
		d.Labels[key] = value
		return d
	}
	unindexed := func(d *cp.PlacementDecision) *cp.PlacementDecision {
		delete(d.Labels, cp.DecisionIndexLabel)
		return d
	}
	for _, tc := range []struct {
		name      string
		decisions []runtime.Object
		change    func(*Options, *cpfake.Clientset)
		id        string
		out       Outcome
		message   string
	}{
		{
			name:      "unknown ClusterProfile",
			decisions: []runtime.Object{decisionSlice(0, "missing")},
			id:        CheckReferenceResolution, out: Failed, message: "references inventory/missing",
		},
		{
			name: "reference in the decision's own namespace",
			decisions: []runtime.Object{func() runtime.Object {
				d := decisionSlice(0, "a")
				d.Decisions[0].ClusterProfileRef.Namespace = ""
				return d
			}()},
			id: CheckReferenceResolution, out: Failed, message: "references decisions/a",
		},
		{
			name:      "ClusterProfiles cannot be listed",
			decisions: []runtime.Object{decisionSlice(0, "a")},
			change:    func(o *Options, c *cpfake.Clientset) { denyProfileList(c) },
			id:        CheckReferenceResolution, out: Unknown, message: "Cannot list ClusterProfiles in inventory",
		},
		{
			name:      "ClusterProfile listed in two slices",
			decisions: []runtime.Object{decisionSlice(0, "a"), decisionSlice(1, "a")},
			id:        CheckReferenceUniqueness, out: Failed, message: "lists inventory/a more than once",
		},
		{
			name:      "ClusterProfile listed twice in one slice",
			decisions: []runtime.Object{decisionSlice(0, "a", "a")},
			id:        CheckReferenceUniqueness, out: Failed, message: "lists inventory/a more than once",
		},
		{
			name:      "later slice without a decision-key",
			decisions: []runtime.Object{decisionSlice(0, "a"), unkeyed(decisionSlice(1, "b"))},
			id:        CheckDecisionKeyCorrelation, out: Failed, message: "decision-index 1 has no decision-key",
		},
		{
			name:      "later slice cannot establish order without a key",
			decisions: []runtime.Object{decisionSlice(0, "a"), unkeyed(decisionSlice(1, "b"))},
			id:        CheckDecisionIndexOrdering, out: Failed, message: "without a decision-key",
		},
		{
			name:      "empty decision-key on a later slice",
			decisions: []runtime.Object{decisionSlice(0, "a"), labeled(decisionSlice(1, "b"), cp.DecisionKeyLabel, "")},
			id:        CheckDecisionKeyCorrelation, out: Failed, message: "decision-index 1 has no decision-key",
		},
		{
			name:      "empty decision-key on a single slice",
			decisions: []runtime.Object{labeled(decisionSlice(0, "a"), cp.DecisionKeyLabel, "")},
			id:        CheckDecisionKeyCorrelation, out: Passed,
		},
		{
			name:      "only later slices share a key",
			decisions: []runtime.Object{decisionSlice(1, "a"), decisionSlice(2, "b")},
			id:        CheckDecisionKeyCorrelation, out: Skipped,
		},
		{
			name:      "first slice shares the key but has no index",
			decisions: []runtime.Object{unindexed(decisionSlice(0, "a")), decisionSlice(1, "b")},
			id:        CheckDecisionKeyCorrelation, out: Skipped, message: "Cannot verify index 0",
		},
		{
			name:      "single slice without labels",
			decisions: []runtime.Object{sampleDecision("d", testScheduler)},
			id:        CheckDecisionKeyCorrelation, out: Passed,
		},
		{
			name:      "duplicate decision-index",
			decisions: []runtime.Object{decisionSlice(0, "a"), labeled(decisionSlice(1, "b"), cp.DecisionIndexLabel, "0")},
			id:        CheckDecisionIndexOrdering, out: Failed, message: "decision-index 0 is on",
		},
		{
			name:      "decision-index does not start at 0",
			decisions: []runtime.Object{decisionSlice(1, "b")},
			id:        CheckDecisionIndexOrdering, out: Failed, message: "slice 0 is missing",
		},
		{
			name:      "gap in decision-index",
			decisions: []runtime.Object{decisionSlice(0, "a"), decisionSlice(2, "b")},
			id:        CheckDecisionIndexOrdering, out: Failed, message: "decision-index 1 is missing",
		},
		{
			name:      "slice without decision-index in an ordered decision",
			decisions: []runtime.Object{decisionSlice(0, "a"), unindexed(decisionSlice(1, "b"))},
			id:        CheckDecisionIndexOrdering, out: Failed, message: "has no decision-index",
		},
		{
			name:      "decision-index that consumers cannot sort",
			decisions: []runtime.Object{labeled(decisionSlice(0, "a"), cp.DecisionIndexLabel, "1a")},
			id:        CheckDecisionIndexOrdering, out: Failed, message: "not a non-negative integer",
		},
		{
			name: "padded and unpadded labels identify the same slice index",
			decisions: []runtime.Object{decisionSlice(0), decisionSlice(1, "a"),
				labeled(decisionSlice(2, "b"), cp.DecisionIndexLabel, "01")},
			id: CheckDecisionIndexOrdering, out: Failed, message: "decision-index 1 is on",
		},
		{
			name:      "no decision-index",
			decisions: []runtime.Object{sampleDecision("d", testScheduler)},
			id:        CheckDecisionIndexOrdering, out: Skipped,
		},
		{
			name:      "placement-key differs across slices",
			decisions: []runtime.Object{decisionSlice(0, "a"), labeled(decisionSlice(1, "b"), cp.PlacementKeyLabel, "other")},
			id:        CheckPlacementKeyPresence, out: Failed, message: "placement-key values app, other",
		},
		{
			name:      "no placement-key",
			decisions: []runtime.Object{sampleDecision("d", testScheduler)},
			id:        CheckPlacementKeyPresence, out: NotSupported, message: "No decision uses placement-key",
		},
		{
			name:      "no schedulerName",
			decisions: []runtime.Object{sampleDecision("d", "")},
			change:    func(o *Options, c *cpfake.Clientset) { o.SchedulerName = "" },
			id:        CheckSchedulerNamePresence, out: NotSupported, message: testSampleSlice,
		},
		{
			name:      "blank scheduler name",
			decisions: []runtime.Object{sampleDecision("d", "  ")},
			change:    func(o *Options, c *cpfake.Clientset) { o.SchedulerName = "" },
			id:        CheckSchedulerNamePresence, out: NotSupported, message: testSampleSlice,
		},
		{
			name: "blank reason",
			decisions: []runtime.Object{func() runtime.Object {
				d := decisionSlice(0, "a")
				d.Decisions[0].Reason = " \t"
				return d
			}()},
			id: CheckDecisionReasonPresence, out: NotSupported, message: "app-0",
		},
		{
			name:      "no decision entries to verify a reason",
			decisions: []runtime.Object{decisionSlice(0)},
			id:        CheckDecisionReasonPresence, out: Skipped, message: "No decision entries",
		},
		{
			name:      "reason observed alongside an empty slice",
			decisions: []runtime.Object{decisionSlice(0), decisionSlice(1, "b")},
			id:        CheckDecisionReasonPresence, out: Passed,
		},
		{
			name:      "decision without a reason",
			decisions: []runtime.Object{sampleDecision("d", testScheduler)},
			id:        CheckDecisionReasonPresence, out: NotSupported, message: testSampleSlice,
		},
		{
			name:      "slice names with no index labels",
			decisions: []runtime.Object{unindexed(decisionSlice(0, "a")), unindexed(decisionSlice(1, "b"))},
			id:        CheckSliceNameMatchesIndex, out: Passed,
		},
		{
			name:      "unindexed slice has a different base",
			decisions: []runtime.Object{decisionSlice(0, "a"), unindexed(namedDecisionSlice("other-1", 1, "b"))},
			id:        CheckSliceNameMatchesIndex, out: NotSupported, message: "decisions/other-1",
		},
		{
			name:      "a lone slice with a plain name has no slice number to carry",
			decisions: []runtime.Object{unindexed(namedDecisionSlice("app-last", 0, "a"))},
			id:        CheckSliceNameMatchesIndex, out: Skipped,
		},
		{
			name: "a plain name alongside a numbered decision",
			decisions: []runtime.Object{sampleDecision("app-canary", testScheduler),
				decisionSlice(0, "a"), decisionSlice(1, "b")},
			id: CheckSliceNameMatchesIndex, out: Passed,
		},
		{
			name: "a plain name inside a multi-slice decision",
			decisions: []runtime.Object{unindexed(namedDecisionSlice("app-last", 0, "a")),
				unindexed(decisionSlice(1, "b"))},
			id: CheckSliceNameMatchesIndex, out: NotSupported, message: "decisions/app-last",
		},
		{
			name:      "name does not match decision-index",
			decisions: []runtime.Object{namedDecisionSlice("app-decision-1", 0, "a")},
			id:        CheckSliceNameMatchesIndex, out: NotSupported, message: "decisions/app-decision-1 (decision-index 0)",
		},
		{
			name:      "slices with different name bases",
			decisions: []runtime.Object{decisionSlice(0, "a"), namedDecisionSlice("other-1", 1, "b")},
			id:        CheckSliceNameMatchesIndex, out: NotSupported, message: "decisions/other-1",
		},
		{
			name:      "scheduler filter matches no decisions",
			decisions: []runtime.Object{sampleDecision("d", testOther)},
			id:        CheckReferenceResolution, out: Unknown, message: `schedulerName "scheduler"`,
		},
		{
			name:      "nothing published",
			decisions: nil,
			id:        CheckReferenceResolution, out: Unknown, message: "No PlacementDecision to verify",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, _, c := decisionOptions(t, tc.decisions...)
			o.SupportedFeatures = featuresOf(placementDecisionCatalog)
			o.RunMode = Development
			if tc.change != nil {
				tc.change(&o, c)
			}
			r, _ := Run(context.Background(), o)
			got := findResult(t, r, tc.id)
			if got.Outcome != tc.out || !strings.Contains(got.Message, tc.message) {
				t.Fatalf("got %s %q, want %s containing %q", got.Outcome, got.Message, tc.out, tc.message)
			}
		})
	}
}

// OCM mirrors each of its PlacementDecisions: decision-key and placement-key are
// the Placement name, decision-index is the decision group index, and names
// count from 1. A group of more than 100 clusters spans two slices of index 0.
func TestUnitOCMShapedDecisions(t *testing.T) {
	ocm := func(name string, profiles ...string) *cp.PlacementDecision {
		d := namedDecisionSlice(name, 0, profiles...)
		d.Decisions[0].Reason = ""
		return d
	}
	o, _, _ := decisionOptions(t, ocm("app-decision-1", "a"), ocm("app-decision-2", "b"))
	o.SupportedFeatures = []string{WorkloadScopedDecisions, SchedulerName}
	o.RunMode = Development
	r, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("unclaimed capabilities failed the run: %v", err)
	}
	for id, want := range map[string]Outcome{
		CheckReferenceResolution:    Passed,
		CheckReferenceUniqueness:    Passed,
		CheckDecisionKeyCorrelation: Passed,
		CheckDecisionIndexOrdering:  Failed,
		CheckDecisionReasonPresence: NotSupported,
		CheckSliceNameMatchesIndex:  NotSupported,
	} {
		if got := findResult(t, r, id).Outcome; got != want {
			t.Errorf("%s: got %s, want %s", id, got, want)
		}
	}
}
