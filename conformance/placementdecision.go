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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	cp "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"
)

const (
	OrderedDecisionSlices   = "OrderedDecisionSlices"
	WorkloadScopedDecisions = "WorkloadScopedDecisions"
	SchedulerName           = "SchedulerName"
	DecisionReason          = "DecisionReason"
	DeterministicSliceNames = "DeterministicSliceNames"
)

const placementDecisionKEP = "keps/sig-multicluster/5313-placement-decision-api/README.md"

// decisionRevisionLabel is named once in KEP-5313 (Consumer Discovery), where consumers
// SHOULD group slices by a shared value during a reschedule. The KEP does not define its
// format or ask producers to set it, and the API types omit it. Slices with equal values
// are treated as one revision, using whatever the scheduler published.
const decisionRevisionLabel = "multicluster.x-k8s.io/decision-revision"

func placementDecisionRef(anchor string) string {
	return kepRef(PlacementDecisionSpecRevision, placementDecisionKEP, anchor)
}

// placementDecisionCatalog lists what a PlacementDecision producer is checked against.
var placementDecisionCatalog = []Requirement{
	{
		ID:          CheckPlacementDecisionAPIAvailability,
		Description: "PlacementDecision is served in multicluster.x-k8s.io/v1alpha2",
		Level:       LevelMust,
		Scope:       ScopeAPI,
		Ref:         placementDecisionRef("api-specification"),
	},
	{
		ID:          CheckPlacementDecisionNamespaced,
		Description: "PlacementDecision is namespace scoped",
		Level:       LevelMust,
		Scope:       ScopeAPI,
		Ref:         placementDecisionRef("api-specification"),
	},
	{
		ID:          CheckReferenceResolution,
		Description: "Every clusterProfileRef names an existing ClusterProfile",
		Level:       LevelMust,
		Scope:       ScopeDecision,
		Ref:         placementDecisionRef("relationship-to-other-sig-multicluster-sig-mc-apis"),
	},
	{
		ID:          CheckReferenceUniqueness,
		Description: "A decision lists each ClusterProfile at most once",
		Level:       LevelMust,
		Scope:       ScopeDecision,
		Ref:         placementDecisionRef("summary"),
	},
	{
		ID:          CheckDecisionKeyCorrelation,
		Description: "All slices of a multi-slice decision share the same non-empty decision-key",
		Level:       LevelMust,
		Scope:       ScopeDecision,
		Ref:         placementDecisionRef("slicing"),
	},
	{
		ID:          CheckDecisionIndexOrdering,
		Description: "Multiple slices of one decision revision have consecutive decision-index values starting at zero",
		Level:       LevelShould,
		Feature:     OrderedDecisionSlices,
		Scope:       ScopeDecision,
		Ref:         placementDecisionRef("slicing"),
	},
	{
		ID:          CheckPlacementKeyPresence,
		Description: "Each decision using placement-key carries one non-empty value on all its slices",
		Level:       LevelMay,
		Feature:     WorkloadScopedDecisions,
		Scope:       ScopeDecision,
		Ref:         placementDecisionRef("slicing"),
	},
	{
		ID:          CheckSchedulerNamePresence,
		Description: "schedulerName is reported",
		Level:       LevelInformative,
		Feature:     SchedulerName,
		Scope:       ScopeDecision,
		Ref:         placementDecisionRef("api-definition"),
	},
	{
		ID:          CheckDecisionReasonPresence,
		Description: "Every decision entry reports a reason",
		Level:       LevelInformative,
		Feature:     DecisionReason,
		Scope:       ScopeDecision,
		Ref:         placementDecisionRef("lifecycle"),
	},
	{
		ID:          CheckSliceNameMatchesIndex,
		Description: "Each decision has a unique name base and distinct numeric suffixes matching decision-index when set",
		Level:       LevelInformative,
		Feature:     DeterministicSliceNames,
		Scope:       ScopeDecision,
		Ref:         placementDecisionRef("consumer-discovery-and-usage"),
	},
}

var placementDecisionResource = servedResource{
	name:              cp.PlacementDecisionSchemeGroupVersionResource.Resource,
	listing:           "placement decisions",
	availabilityCheck: CheckPlacementDecisionAPIAvailability,
	namespacedCheck:   CheckPlacementDecisionNamespaced,
}

var placementDecisionProducer = profile{
	name:     PlacementDecisionProducerProfile,
	api:      PlacementDecisionAPI,
	spec:     Specification{Revision: PlacementDecisionSpecRevision, URL: placementDecisionRef("")},
	catalog:  placementDecisionCatalog,
	features: featuresOf(placementDecisionCatalog),
	digest:   digestOf(placementDecisionCatalog),
	environment: func(o Options) Environment {
		return Environment{
			DecisionNamespace: o.DecisionNamespace,
			SchedulerName:     o.SchedulerName,
			ObservedDecisions: []ObjectReference{},
		}
	},
	validateEnvironment: func(e Environment) error {
		if e.DecisionNamespace == "" {
			return errors.New("decision-namespace is required: select the namespace a scheduler publishes to")
		}
		return nil
	},
	observed: func(e Environment) (string, string, []ObjectReference) {
		return "decision", e.DecisionNamespace, e.ObservedDecisions
	},
	namespaceColumn: "Decision namespace",
	observe:         observePlacementDecisions,
}

// Slices belong to one revision and correlate by key or, for the naming check, by name base.
type decisionGroup struct {
	key      string // common decision-key, empty when absent or conflicting
	revision string
	slices   []cp.PlacementDecision
}

func (g decisionGroup) name() string {
	if g.key == "" {
		return sliceName(g.slices[0])
	}
	name := "decision-key " + strconv.Quote(g.key)
	if g.revision != "" {
		name += " revision " + strconv.Quote(g.revision)
	}
	return name
}

type decisionSnapshot struct {
	discovered
	// decisions are the slices published by the scheduler under test, sorted by name.
	decisions []cp.PlacementDecision
	groups    []decisionGroup
	// namedGroups also connect slices that share a name base. Only the naming check reads
	// them, so claiming a naming scheme cannot change a required check.
	namedGroups []decisionGroup
	listError   error
	// profiles are the ClusterProfiles in every namespace a reference points to.
	profiles      map[types.NamespacedName]bool
	profileErrors map[string]error
}

func observePlacementDecisions(
	ctx context.Context,
	o Options,
	r *ConformanceReport,
) (func(Requirement) TestResult, error) {
	if err := readNamespace(ctx, o, "decision", o.DecisionNamespace); err != nil {
		return nil, err
	}
	var s decisionSnapshot
	s.resources, s.apiError = serverResources(ctx, o.Kubernetes.Discovery())
	s.listError = s.apiError
	if s.apiError == nil {
		var list *cp.PlacementDecisionList
		list, s.listError = o.ClusterInventory.ApisV1alpha2().PlacementDecisions(o.DecisionNamespace).List(
			ctx,
			metav1.ListOptions{},
		)
		if s.listError == nil {
			s.decisions = slices.DeleteFunc(list.Items, func(d cp.PlacementDecision) bool {
				return o.SchedulerName != "" && d.SchedulerName != o.SchedulerName
			})
		}
	}
	slices.SortFunc(s.decisions, func(a, b cp.PlacementDecision) int { return strings.Compare(a.Name, b.Name) })
	s.groups = groupDecisions(s.decisions, false)
	s.namedGroups = groupDecisions(s.decisions, true)
	s.profiles, s.profileErrors = listReferencedProfiles(ctx, o, s.decisions)
	for _, d := range s.decisions {
		r.Environment.ObservedDecisions = append(r.Environment.ObservedDecisions, referenceTo(d.ObjectMeta))
	}
	return func(req Requirement) TestResult { return checkDecisions(req, s) }, nil
}

func groupDecisions(decisions []cp.PlacementDecision, byName bool) []decisionGroup {
	// A slice can connect two previously separate groups through its key and, with byName, its name.
	// Keep a representative slice for each group until all connections are known.
	parent := make([]int, len(decisions))
	root := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	type identity struct{ value, revision string }
	keys, bases := map[identity]int{}, map[identity]int{}
	connect := func(i int, seen map[identity]int, value, revision string) {
		id := identity{value, revision}
		if first, ok := seen[id]; ok {
			parent[root(i)] = root(first)
		} else {
			seen[id] = i
		}
	}
	for i, d := range decisions {
		parent[i] = i
		revision := d.Labels[decisionRevisionLabel]
		if key := d.Labels[cp.DecisionKeyLabel]; key != "" {
			connect(i, keys, key, revision)
		}
		if byName {
			if base, index := splitSliceName(d.Name); index != "" {
				connect(i, bases, base, revision)
			}
		}
	}
	var groups []decisionGroup
	byRoot := map[int]int{}
	for i, d := range decisions {
		r := root(i)
		g, ok := byRoot[r]
		key := d.Labels[cp.DecisionKeyLabel]
		if !ok {
			g = len(groups)
			byRoot[r] = g
			groups = append(groups, decisionGroup{key: key, revision: d.Labels[decisionRevisionLabel]})
		} else if groups[g].key != key {
			groups[g].key = ""
		}
		groups[g].slices = append(groups[g].slices, d)
	}
	return groups
}

// listReferencedProfiles lists ClusterProfiles once per referenced namespace,
// which may lie outside the decision namespace.
func listReferencedProfiles(
	ctx context.Context,
	o Options,
	decisions []cp.PlacementDecision,
) (map[types.NamespacedName]bool, map[string]error) {
	namespaces := []string{}
	for _, d := range decisions {
		for _, e := range d.Decisions {
			namespaces = append(namespaces, profileRef(d, e).Namespace)
		}
	}
	slices.Sort(namespaces)
	profiles, errs := map[types.NamespacedName]bool{}, map[string]error{}
	for _, namespace := range slices.Compact(namespaces) {
		list, err := o.ClusterInventory.ApisV1alpha2().ClusterProfiles(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			errs[namespace] = err
			continue
		}
		for _, p := range list.Items {
			profiles[types.NamespacedName{Namespace: p.Namespace, Name: p.Name}] = true
		}
	}
	return profiles, errs
}

// profileRef resolves a reference; an empty namespace means the decision's own.
func profileRef(d cp.PlacementDecision, e cp.ClusterDecision) types.NamespacedName {
	namespace := e.ClusterProfileRef.Namespace
	if namespace == "" {
		namespace = d.Namespace
	}
	return types.NamespacedName{Namespace: namespace, Name: e.ClusterProfileRef.Name}
}

func sliceName(d cp.PlacementDecision) string {
	return types.NamespacedName{Namespace: d.Namespace, Name: d.Name}.String()
}

// decimalIndex removes leading zeros and returns "" for anything other than decimal digits.
func decimalIndex(value string) string {
	if value == "" {
		return ""
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return ""
		}
	}
	if index := strings.TrimLeft(value, "0"); index != "" {
		return index
	}
	return "0"
}

func checkDecisions(req Requirement, s decisionSnapshot) TestResult {
	if req.ID == CheckPlacementDecisionAPIAvailability || req.ID == CheckPlacementDecisionNamespaced {
		return checkAPI(req, s.discovered, placementDecisionResource, s.listError)
	}
	if s.listError != nil {
		return outcome(req, Unknown, "Cannot list placement decisions: "+s.listError.Error())
	}
	if len(s.decisions) == 0 {
		return outcome(req, Unknown, "No PlacementDecision to verify; publish at least one decision before running")
	}
	switch req.ID {
	case CheckReferenceResolution:
		return checkReferences(req, s)
	case CheckReferenceUniqueness:
		return checkUniqueReferences(req, s.groups)
	case CheckDecisionKeyCorrelation:
		return checkDecisionKeys(req, s.decisions)
	case CheckDecisionIndexOrdering:
		return checkIndexOrdering(req, s.groups)
	case CheckPlacementKeyPresence:
		return checkPlacementKeys(req, s.groups)
	case CheckSliceNameMatchesIndex:
		return checkSliceNames(req, s.namedGroups)
	case CheckSchedulerNamePresence:
		return checkSchedulerNames(req, s.decisions)
	case CheckDecisionReasonPresence:
		return checkDecisionReasons(req, s.decisions)
	}
	return outcome(req, Unknown, "No check implemented for "+req.ID)
}

func checkReferences(req Requirement, s decisionSnapshot) TestResult {
	missing := []string{}
	for _, d := range s.decisions {
		for _, e := range d.Decisions {
			ref := profileRef(d, e)
			if _, unlisted := s.profileErrors[ref.Namespace]; !unlisted && !s.profiles[ref] {
				missing = append(missing, sliceName(d)+" references "+ref.String())
			}
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return outcome(req, Failed, "No such ClusterProfile: "+strings.Join(slices.Compact(missing), ", "))
	}
	if len(s.profileErrors) > 0 {
		reasons := []string{}
		for _, namespace := range slices.Sorted(maps.Keys(s.profileErrors)) {
			reasons = append(reasons, namespace+": "+s.profileErrors[namespace].Error())
		}
		return outcome(req, Unknown, "Cannot list ClusterProfiles in "+strings.Join(reasons, "; "))
	}
	return outcome(req, Passed, "")
}

func checkUniqueReferences(req Requirement, groups []decisionGroup) TestResult {
	duplicates := []string{}
	for _, g := range groups {
		listedIn := map[types.NamespacedName]string{}
		for _, d := range g.slices {
			for _, e := range d.Decisions {
				ref := profileRef(d, e)
				if first, ok := listedIn[ref]; ok {
					duplicates = append(
						duplicates,
						fmt.Sprintf("%s lists %s more than once (%s, %s)", g.name(), ref, first, sliceName(d)),
					)
					continue
				}
				listedIn[ref] = sliceName(d)
			}
		}
	}
	if len(duplicates) > 0 {
		return outcome(req, Failed, strings.Join(duplicates, "; "))
	}
	return outcome(req, Passed, "")
}

func checkDecisionKeys(req Requirement, decisions []cp.PlacementDecision) TestResult {
	var violations []string
	byKey := map[string][]*cp.PlacementDecision{}
	for i, d := range decisions {
		if key := d.Labels[cp.DecisionKeyLabel]; key != "" {
			byKey[key] = append(byKey[key], &decisions[i])
		} else if index := decimalIndex(d.Labels[cp.DecisionIndexLabel]); index != "" && index != "0" {
			violations = append(violations, fmt.Sprintf("%s: decision-index %s has no decision-key", sliceName(d), index))
		}
	}
	if len(violations) > 0 {
		return outcome(req, Failed, strings.Join(violations, "; "))
	}
	var incomplete []string
	for _, key := range slices.Sorted(maps.Keys(byKey)) {
		if index := firstUnverifiedSliceIndex(byKey[key]); index != "" {
			incomplete = append(incomplete, fmt.Sprintf("Cannot verify index %s for decision-key %q", index, key))
		}
	}
	if len(incomplete) > 0 {
		return outcome(req, Skipped, strings.Join(incomplete, "; "))
	}
	return outcome(req, Passed, "")
}

// A published index implies earlier positions.
// Pool slices with the same key across revisions, since an in-place reschedule may update one slice at a time.
func firstUnverifiedSliceIndex(decisions []*cp.PlacementDecision) string {
	labeled := map[string]bool{}
	for _, d := range decisions {
		if index := decimalIndex(d.Labels[cp.DecisionIndexLabel]); index != "" {
			labeled[index] = true
		}
	}
	for i := 0; len(labeled) > 0; i++ {
		index := strconv.Itoa(i)
		if !labeled[index] {
			return index
		}
		delete(labeled, index)
	}
	return ""
}

// firstMissingIndex is also the length of the observed consecutive prefix.
func firstMissingIndex[T any](indexes map[string]T) int {
	for i := 0; ; i++ {
		if _, ok := indexes[strconv.Itoa(i)]; !ok {
			return i
		}
	}
}

// An in-place update can leave earlier positions visible only in another revision of the same key.
func observedIndexPrefixes(groups []decisionGroup) map[string]int {
	byKey := map[string]map[string]bool{}
	for _, g := range groups {
		if g.key == "" {
			continue
		}
		if byKey[g.key] == nil {
			byKey[g.key] = map[string]bool{}
		}
		for _, d := range g.slices {
			if index := decimalIndex(d.Labels[cp.DecisionIndexLabel]); index != "" {
				byKey[g.key][index] = true
			}
		}
	}
	prefixes := map[string]int{}
	for key, indexes := range byKey {
		prefixes[key] = firstMissingIndex(indexes)
	}
	return prefixes
}

func checkIndexOrdering(req Requirement, groups []decisionGroup) TestResult {
	prefixes := observedIndexPrefixes(groups)
	var problems, incomplete []string
	observedSequence := false
	for _, g := range groups {
		uses, issues, gap := checkRevisionIndexes(g, prefixes[g.key])
		if !uses {
			continue
		}
		observedSequence = observedSequence || len(g.slices) > 1
		for _, issue := range issues {
			problems = append(problems, g.name()+": "+issue)
		}
		if gap != "" {
			incomplete = append(incomplete, g.name()+": "+gap)
		}
	}
	if len(problems) > 0 {
		return outcome(req, Failed, "Inconsistent when observed: "+strings.Join(problems, "; "))
	}
	if len(incomplete) > 0 {
		return outcome(req, Skipped, strings.Join(incomplete, "; "))
	}
	if !observedSequence {
		return outcome(req, Skipped, "No multi-slice decision revision uses decision-index")
	}
	return outcome(req, Passed, "")
}

// checkRevisionIndexes distinguishes an observed violation from a gap accounted for by another revision.
func checkRevisionIndexes(g decisionGroup, observedPrefix int) (uses bool, problems []string, incomplete string) {
	byIndex := map[string][]string{}
	withinPrefix := true
	for _, d := range g.slices {
		value, present := d.Labels[cp.DecisionIndexLabel]
		uses = uses || present
		index := decimalIndex(value)
		switch {
		case !present:
			problems = append(problems, sliceName(d)+" has no decision-index")
		case index == "":
			problems = append(problems, fmt.Sprintf("%s has decision-index %q, not a non-negative integer", sliceName(d), value))
		default:
			byIndex[index] = append(byIndex[index], sliceName(d))
			n, err := strconv.Atoi(index)
			withinPrefix = withinPrefix && err == nil && n < observedPrefix
		}
	}
	for _, index := range slices.Sorted(maps.Keys(byIndex)) {
		if names := byIndex[index]; len(names) > 1 {
			problems = append(problems, fmt.Sprintf("decision-index %s is on %s", index, strings.Join(names, ", ")))
		}
	}
	if missing := firstMissingIndex(byIndex); missing < len(byIndex) {
		if withinPrefix {
			incomplete = fmt.Sprintf("index %d is visible only in another revision", missing)
		} else {
			// Earlier gaps in this revision may already be visible elsewhere under the same key.
			missing = max(missing, observedPrefix)
			if missing == 0 {
				problems = append(problems, "slice 0 is missing from the observed decision")
			} else {
				problems = append(problems, fmt.Sprintf("decision-index %d is missing", missing))
			}
		}
	}
	return uses, problems, incomplete
}

func checkPlacementKeys(req Requirement, groups []decisionGroup) TestResult {
	missing, mixed := []string{}, []string{}
	observed := false
	for _, g := range groups {
		if !slices.ContainsFunc(g.slices, func(d cp.PlacementDecision) bool {
			_, present := d.Labels[cp.PlacementKeyLabel]
			return present
		}) {
			continue
		}
		observed = true
		values := map[string]bool{}
		for _, d := range g.slices {
			if key := d.Labels[cp.PlacementKeyLabel]; key != "" {
				values[key] = true
			} else {
				missing = append(missing, sliceName(d))
			}
		}
		if len(values) > 1 {
			mixed = append(mixed, fmt.Sprintf("%s has placement-key values %s",
				g.name(), strings.Join(slices.Sorted(maps.Keys(values)), ", ")))
		}
	}
	if len(mixed) > 0 {
		return outcome(req, Failed, strings.Join(mixed, "; "))
	}
	if !observed {
		return outcome(req, NotSupported, "No decision uses placement-key")
	}
	return unmet(req, "Not reported on: ", missing)
}

func checkSliceNames(req Requirement, groups []decisionGroup) TestResult {
	mismatched := []string{}
	checkedAny := false
	for _, g := range groups {
		base := ""
		decisionKeys := map[string]bool{}
		nameByIndex := map[string]string{}
		for _, d := range g.slices {
			prefix, suffix := splitSliceName(d.Name)
			label, labeled := d.Labels[cp.DecisionIndexLabel]
			if len(g.slices) == 1 && !labeled && suffix == "" {
				continue // a decision of one slice has no slice number to carry in its name
			}
			checkedAny = true
			if suffix == "" || base != "" && prefix != base || labeled && suffix != decimalIndex(label) {
				name := sliceName(d)
				if labeled {
					name += " (decision-index " + label + ")"
				}
				mismatched = append(mismatched, name)
				continue
			}
			base = prefix
			if key := d.Labels[cp.DecisionKeyLabel]; key != "" {
				decisionKeys[key] = true
			}
			if first, found := nameByIndex[suffix]; found {
				mismatched = append(mismatched, fmt.Sprintf("%s and %s both name index %s", first, sliceName(d), suffix))
			} else {
				nameByIndex[suffix] = sliceName(d)
			}
		}
		if len(decisionKeys) > 1 {
			mismatched = append(mismatched, fmt.Sprintf("base %q is shared by decision-keys %s",
				base, strings.Join(slices.Sorted(maps.Keys(decisionKeys)), ", ")))
		}
	}
	if !checkedAny {
		return outcome(req, Skipped, "Only unindexed single-slice decisions with plain names were observed")
	}
	return unmet(req, "Inconsistent slice name: ", mismatched)
}

// splitSliceName returns the base and decimal index in <base>-<slice-index>.
func splitSliceName(name string) (base, index string) {
	cut := strings.LastIndexByte(name, '-')
	if cut <= 0 {
		return "", ""
	}
	return name[:cut], decimalIndex(name[cut+1:])
}

func checkSchedulerNames(req Requirement, decisions []cp.PlacementDecision) TestResult {
	missing := []string{}
	for _, d := range decisions {
		if d.SchedulerName == "" {
			missing = append(missing, sliceName(d))
		}
	}
	return unmet(req, "Not reported on: ", missing)
}

func checkDecisionReasons(req Requirement, decisions []cp.PlacementDecision) TestResult {
	missing := []string{}
	entries := 0
	for _, d := range decisions {
		entries += len(d.Decisions)
		if slices.ContainsFunc(d.Decisions, func(e cp.ClusterDecision) bool { return e.Reason == "" }) {
			missing = append(missing, sliceName(d))
		}
	}
	if entries == 0 {
		return outcome(req, Skipped, "No decision entries to verify a reason")
	}
	return unmet(req, "Not reported on: ", missing)
}
