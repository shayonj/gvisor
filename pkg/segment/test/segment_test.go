// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package segment

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

const (
	// testSize is the baseline number of elements inserted into sets under
	// test, and is chosen to be large enough to ensure interesting amounts of
	// tree rebalancing.
	//
	// Note that because checkSet is called between each insertion/removal in
	// some tests that use it, tests may be quadratic in testSize.
	testSize = 8000

	// valueOffset is the difference between the value and start of test
	// segments.
	valueOffset = 100000

	// intervalLength is the interval used by random gap tests.
	intervalLength = 10
)

func shuffle(xs []int) {
	rand.Shuffle(len(xs), func(i, j int) { xs[i], xs[j] = xs[j], xs[i] })
}

func randIntervalPermutation(size int) []int {
	p := make([]int, size)
	for i := range p {
		p[i] = intervalLength * i
	}
	shuffle(p)
	return p
}

// validate can be passed to Check.
func validate(nr int, r Range, v int) error {
	if got, want := v, r.Start+valueOffset; got != want {
		return fmt.Errorf("segment %d has key %d, value %d (expected %d)", nr, r.Start, got, want)
	}
	return nil
}

// checkSetMaxGap returns an error if maxGap inside all nodes of s is not well
// maintained.
func checkSetMaxGap(s *gapSet) error {
	n := s.root
	return checkNodeMaxGap(&n)
}

// checkNodeMaxGap returns an error if maxGap inside the subtree rooted by n is
// not well maintained.
func checkNodeMaxGap(n *gapnode) error {
	var max int
	if !n.hasChildren {
		max = n.calculateMaxGapLeaf()
	} else {
		for i := 0; i <= n.nrSegments; i++ {
			child := n.children[i]
			if err := checkNodeMaxGap(child); err != nil {
				return err
			}
			if temp := child.maxGap.Get(); i == 0 || temp > max {
				max = temp
			}
		}
	}
	if max != n.maxGap.Get() {
		return fmt.Errorf("maxGap wrong in node\n%vexpected: %d got: %d", n, max, n.maxGap)
	}
	return nil
}

func TestAddRandom(t *testing.T) {
	var s Set
	order := rand.Perm(testSize)
	var nrInsertions int
	for i, j := range order {
		s.InsertWithoutMergingRange(Range{j, j + 1}, j+valueOffset)
		nrInsertions++
		if err := s.segmentTestCheck(nrInsertions, validate); err != nil {
			t.Errorf("Iteration %d: %v", i, err)
			break
		}
	}
	if got, want := s.countSegments(), nrInsertions; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Insertion order: %v", order[:nrInsertions])
		t.Logf("Set contents:\n%v", &s)
	}
}

func TestRemoveRandom(t *testing.T) {
	var s Set
	for i := 0; i < testSize; i++ {
		s.InsertWithoutMergingRange(Range{i, i + 1}, i+valueOffset)
	}
	order := rand.Perm(testSize)
	var nrRemovals int
	for i, j := range order {
		seg := s.FindSegment(j)
		if !seg.Ok() {
			t.Errorf("Iteration %d: failed to find segment with key %d", i, j)
			break
		}
		s.Remove(seg)
		nrRemovals++
		if err := s.segmentTestCheck(testSize-nrRemovals, validate); err != nil {
			t.Errorf("Iteration %d: %v", i, err)
			break
		}
	}
	if got, want := s.countSegments(), testSize-nrRemovals; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Removal order: %v", order[:nrRemovals])
		t.Logf("Set contents:\n%v", &s)
		t.FailNow()
	}
}

func TestMaxGapAddRandom(t *testing.T) {
	var s gapSet
	order := rand.Perm(testSize)
	var nrInsertions int
	for i, j := range order {
		s.InsertWithoutMergingRange(Range{j, j + 1}, j+valueOffset)
		nrInsertions++
		if err := s.segmentTestCheck(nrInsertions, validate); err != nil {
			t.Errorf("Iteration %d: %v", i, err)
			break
		}
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When inserting %d: %v", j, err)
			break
		}
	}
	if got, want := s.countSegments(), nrInsertions; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Insertion order: %v", order[:nrInsertions])
		t.Logf("Set contents:\n%v", &s)
	}
}

func TestMaxGapAddRandomWithRandomInterval(t *testing.T) {
	var s gapSet
	order := randIntervalPermutation(testSize)
	var nrInsertions int
	for i, j := range order {
		s.InsertWithoutMergingRange(Range{j, j + rand.Intn(intervalLength-1) + 1}, j+valueOffset)
		nrInsertions++
		if err := s.segmentTestCheck(nrInsertions, validate); err != nil {
			t.Errorf("Iteration %d: %v", i, err)
			break
		}
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When inserting %d: %v", j, err)
			break
		}
	}
	if got, want := s.countSegments(), nrInsertions; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Insertion order: %v", order[:nrInsertions])
		t.Logf("Set contents:\n%v", &s)
	}
}

func TestMaxGapAddRandomWithMerge(t *testing.T) {
	var s gapSet
	order := randIntervalPermutation(testSize)
	for _, j := range order {
		s.InsertRange(Range{j, j + intervalLength}, 0)
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When inserting %d: %v", j, err)
			break
		}
	}
	if got, want := s.countSegments(), 1; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Insertion order: %v", order)
		t.Logf("Set contents:\n%v", &s)
	}
}

func TestMaxGapRemoveRandom(t *testing.T) {
	var s gapSet
	for i := 0; i < testSize; i++ {
		s.InsertWithoutMergingRange(Range{i, i + 1}, i+valueOffset)
	}
	order := rand.Perm(testSize)
	var nrRemovals int
	for i, j := range order {
		seg := s.FindSegment(j)
		if !seg.Ok() {
			t.Errorf("Iteration %d: failed to find segment with key %d", i, j)
			break
		}
		temprange := seg.Range()
		s.Remove(seg)
		nrRemovals++
		if err := s.segmentTestCheck(testSize-nrRemovals, validate); err != nil {
			t.Errorf("Iteration %d: %v", i, err)
			break
		}
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When removing %v: %v", temprange, err)
			break
		}
	}
	if got, want := s.countSegments(), testSize-nrRemovals; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Removal order: %v", order[:nrRemovals])
		t.Logf("Set contents:\n%v", &s)
		t.FailNow()
	}
}

func TestMaxGapRemoveHalfRandom(t *testing.T) {
	var s gapSet
	for i := 0; i < testSize; i++ {
		s.InsertWithoutMergingRange(Range{intervalLength * i, intervalLength*i + rand.Intn(intervalLength-1) + 1}, intervalLength*i+valueOffset)
	}
	order := randIntervalPermutation(testSize)
	order = order[:testSize/2]
	var nrRemovals int
	for i, j := range order {
		seg := s.FindSegment(j)
		if !seg.Ok() {
			t.Errorf("Iteration %d: failed to find segment with key %d", i, j)
			break
		}
		temprange := seg.Range()
		s.Remove(seg)
		nrRemovals++
		if err := s.segmentTestCheck(testSize-nrRemovals, validate); err != nil {
			t.Errorf("Iteration %d: %v", i, err)
			break
		}
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When removing %v: %v", temprange, err)
			break
		}
	}
	if got, want := s.countSegments(), testSize-nrRemovals; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Removal order: %v", order[:nrRemovals])
		t.Logf("Set contents:\n%v", &s)
		t.FailNow()
	}
}

func TestMaxGapRemoveHalfRandomWithMerge(t *testing.T) {
	var s gapSet
	s.InsertRange(Range{0, intervalLength * testSize}, 0)
	order := randIntervalPermutation(testSize)
	order = order[:testSize/2]
	var nrRemovals int
	for _, j := range order {
		temprange := Range{j, j + intervalLength}
		s.RemoveFullRange(temprange)
		nrRemovals++
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When removing %v: %v", temprange, err)
			break
		}
	}
	if t.Failed() {
		t.Logf("Removal order: %v", order[:nrRemovals])
		t.Logf("Set contents:\n%v", &s)
		t.FailNow()
	}
}

func TestNextLargeEnoughGap(t *testing.T) {
	var s gapSet
	order := randIntervalPermutation(testSize * 2)
	order = order[:testSize]
	for _, j := range order {
		s.InsertRange(Range{j, j + rand.Intn(intervalLength-1) + 1}, j+valueOffset)
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When inserting %d: %v", j, err)
			break
		}
	}
	shuffle(order)
	order = order[:testSize/2]
	for _, j := range order {
		seg := s.FindSegment(j)
		if !seg.Ok() {
			continue
		}
		temprange := seg.Range()
		s.Remove(seg)
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When removing %v: %v", temprange, err)
			break
		}
	}
	minSize := 7
	var gapArr1 []int
	for gap := s.LowerBoundGap(0).NextLargeEnoughGap(minSize); gap.Ok(); gap = gap.NextLargeEnoughGap(minSize) {
		if gap.Range().Length() < minSize {
			t.Errorf("NextLargeEnoughGap wrong, gap %v has length %d, wanted %d", gap.Range(), gap.Range().Length(), minSize)
		} else {
			gapArr1 = append(gapArr1, gap.Range().Start)
		}
	}
	var gapArr2 []int
	for gap := s.LowerBoundGap(0).NextGap(); gap.Ok(); gap = gap.NextGap() {
		if gap.Range().Length() >= minSize {
			gapArr2 = append(gapArr2, gap.Range().Start)
		}
	}

	if !slices.Equal(gapArr2, gapArr1) {
		t.Errorf("Search result not correct, got: %v, wanted: %v", gapArr1, gapArr2)
	}
	if t.Failed() {
		t.Logf("Set contents:\n%v", &s)
		t.FailNow()
	}
}

func TestPrevLargeEnoughGap(t *testing.T) {
	var s gapSet
	order := randIntervalPermutation(testSize * 2)
	order = order[:testSize]
	for _, j := range order {
		s.InsertRange(Range{j, j + rand.Intn(intervalLength-1) + 1}, j+valueOffset)
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When inserting %d: %v", j, err)
			break
		}
	}
	end := s.LastSegment().End()
	shuffle(order)
	order = order[:testSize/2]
	for _, j := range order {
		seg := s.FindSegment(j)
		if !seg.Ok() {
			continue
		}
		temprange := seg.Range()
		s.Remove(seg)
		if err := checkSetMaxGap(&s); err != nil {
			t.Errorf("When removing %v: %v", temprange, err)
			break
		}
	}
	minSize := 7
	var gapArr1 []int
	for gap := s.UpperBoundGap(end + intervalLength).PrevLargeEnoughGap(minSize); gap.Ok(); gap = gap.PrevLargeEnoughGap(minSize) {
		if gap.Range().Length() < minSize {
			t.Errorf("PrevLargeEnoughGap wrong, gap length %d, wanted %d", gap.Range().Length(), minSize)
		} else {
			gapArr1 = append(gapArr1, gap.Range().Start)
		}
	}
	var gapArr2 []int
	for gap := s.UpperBoundGap(end + intervalLength).PrevGap(); gap.Ok(); gap = gap.PrevGap() {
		if gap.Range().Length() >= minSize {
			gapArr2 = append(gapArr2, gap.Range().Start)
		}
	}
	if !slices.Equal(gapArr2, gapArr1) {
		t.Errorf("Search result not correct, got: %v, wanted: %v", gapArr1, gapArr2)
	}
	if t.Failed() {
		t.Logf("Set contents:\n%v", &s)
		t.FailNow()
	}
}

func TestAddSequentialAdjacent(t *testing.T) {
	var s Set
	var nrInsertions int
	for i := 0; i < testSize; i++ {
		s.InsertWithoutMergingRange(Range{i, i + 1}, i+valueOffset)
		nrInsertions++
		if err := s.segmentTestCheck(nrInsertions, validate); err != nil {
			t.Errorf("Iteration %d: %v", i, err)
			break
		}
	}
	if got, want := s.countSegments(), nrInsertions; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Set contents:\n%v", &s)
	}

	first := s.FirstSegment()
	gotSeg, gotGap := first.PrevNonEmpty()
	if wantGap := s.FirstGap(); gotSeg.Ok() || gotGap != wantGap {
		t.Errorf("FirstSegment().PrevNonEmpty(): got (%v, %v), wanted (<terminal iterator>, %v)", gotSeg, gotGap, wantGap)
	}
	gotSeg, gotGap = first.NextNonEmpty()
	if wantSeg := first.NextSegment(); gotSeg != wantSeg || gotGap.Ok() {
		t.Errorf("FirstSegment().NextNonEmpty(): got (%v, %v), wanted (%v, <terminal iterator>)", gotSeg, gotGap, wantSeg)
	}

	last := s.LastSegment()
	gotSeg, gotGap = last.PrevNonEmpty()
	if wantSeg := last.PrevSegment(); gotSeg != wantSeg || gotGap.Ok() {
		t.Errorf("LastSegment().PrevNonEmpty(): got (%v, %v), wanted (%v, <terminal iterator>)", gotSeg, gotGap, wantSeg)
	}
	gotSeg, gotGap = last.NextNonEmpty()
	if wantGap := s.LastGap(); gotSeg.Ok() || gotGap != wantGap {
		t.Errorf("LastSegment().NextNonEmpty(): got (%v, %v), wanted (<terminal iterator>, %v)", gotSeg, gotGap, wantGap)
	}

	for seg := first.NextSegment(); seg != last; seg = seg.NextSegment() {
		gotSeg, gotGap = seg.PrevNonEmpty()
		if wantSeg := seg.PrevSegment(); gotSeg != wantSeg || gotGap.Ok() {
			t.Errorf("%v.PrevNonEmpty(): got (%v, %v), wanted (%v, <terminal iterator>)", seg, gotSeg, gotGap, wantSeg)
		}
		gotSeg, gotGap = seg.NextNonEmpty()
		if wantSeg := seg.NextSegment(); gotSeg != wantSeg || gotGap.Ok() {
			t.Errorf("%v.NextNonEmpty(): got (%v, %v), wanted (%v, <terminal iterator>)", seg, gotSeg, gotGap, wantSeg)
		}
	}
}

func TestAddSequentialNonAdjacent(t *testing.T) {
	var s Set
	var nrInsertions int
	for i := 0; i < testSize; i++ {
		// The range here differs from TestAddSequentialAdjacent so that
		// consecutive segments are not adjacent.
		s.InsertWithoutMergingRange(Range{2 * i, 2*i + 1}, 2*i+valueOffset)
		nrInsertions++
		if err := s.segmentTestCheck(nrInsertions, validate); err != nil {
			t.Errorf("Iteration %d: %v", i, err)
			break
		}
	}
	if got, want := s.countSegments(), nrInsertions; got != want {
		t.Errorf("Wrong final number of segments: got %d, wanted %d", got, want)
	}
	if t.Failed() {
		t.Logf("Set contents:\n%v", &s)
	}

	for seg := s.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		gotSeg, gotGap := seg.PrevNonEmpty()
		if wantGap := seg.PrevGap(); gotSeg.Ok() || gotGap != wantGap {
			t.Errorf("%v.PrevNonEmpty(): got (%v, %v), wanted (<terminal iterator>, %v)", seg, gotSeg, gotGap, wantGap)
		}
		gotSeg, gotGap = seg.NextNonEmpty()
		if wantGap := seg.NextGap(); gotSeg.Ok() || gotGap != wantGap {
			t.Errorf("%v.NextNonEmpty(): got (%v, %v), wanted (<terminal iterator>, %v)", seg, gotSeg, gotGap, wantGap)
		}
	}
}

func TestMerge(t *testing.T) {
	tests := []struct {
		name      string
		initial   []Range
		split     bool
		splitAddr int
		final     []Range
	}{
		{
			name:    "InsertRange merges after existing segment",
			initial: []Range{{1000, 1100}, {1100, 1200}},
			final:   []Range{{1000, 1200}},
		},
		{
			name:    "InsertRange merges before existing segment",
			initial: []Range{{1100, 1200}, {1000, 1100}},
			final:   []Range{{1000, 1200}},
		},
		{
			name:    "InsertRange merges between existing segments",
			initial: []Range{{1000, 1100}, {1200, 1300}, {1100, 1200}},
			final:   []Range{{1000, 1300}},
		},
	}
Tests:
	for _, test := range tests {
		var s Set
		for _, r := range test.initial {
			s.InsertRange(r, 0)
		}
		var i int
		for seg := s.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			if i > len(test.final) {
				t.Errorf("%s: Incorrect number of segments: got %d, wanted %d; set contents:\n%v", test.name, s.countSegments(), len(test.final), &s)
				continue Tests
			}
			if got, want := seg.Range(), test.final[i]; got != want {
				t.Errorf("%s: Segment %d mismatch: got %v, wanted %v; set contents:\n%v", test.name, i, got, want, &s)
				continue Tests
			}
			i++
		}
		if i < len(test.final) {
			t.Errorf("%s: Incorrect number of segments: got %d, wanted %d; set contents:\n%v", test.name, i, len(test.final), &s)
		}
	}
}

func TestIsolate(t *testing.T) {
	tests := []struct {
		name    string
		initial Range
		bounds  Range
		final   []Range
	}{
		{
			name:    "Isolate does not split a segment that falls inside bounds",
			initial: Range{100, 200},
			bounds:  Range{100, 200},
			final:   []Range{{100, 200}},
		},
		{
			name:    "Isolate splits at beginning of segment",
			initial: Range{50, 200},
			bounds:  Range{100, 200},
			final:   []Range{{50, 100}, {100, 200}},
		},
		{
			name:    "Isolate splits at end of segment",
			initial: Range{100, 250},
			bounds:  Range{100, 200},
			final:   []Range{{100, 200}, {200, 250}},
		},
		{
			name:    "Isolate splits at beginning and end of segment",
			initial: Range{50, 250},
			bounds:  Range{100, 200},
			final:   []Range{{50, 100}, {100, 200}, {200, 250}},
		},
	}
Tests:
	for _, test := range tests {
		var s Set
		seg := s.Insert(s.FirstGap(), test.initial, 0)
		seg = s.Isolate(seg, test.bounds)
		if !test.bounds.IsSupersetOf(seg.Range()) {
			t.Errorf("%s: Isolated segment %v lies outside bounds %v; set contents:\n%v", test.name, seg.Range(), test.bounds, &s)
		}
		var i int
		for seg := s.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			if i > len(test.final) {
				t.Errorf("%s: Incorrect number of segments: got %d, wanted %d; set contents:\n%v", test.name, s.countSegments(), len(test.final), &s)
				continue Tests
			}
			if got, want := seg.Range(), test.final[i]; got != want {
				t.Errorf("%s: Segment %d mismatch: got %v, wanted %v; set contents:\n%v", test.name, i, got, want, &s)
				continue Tests
			}
			i++
		}
		if i < len(test.final) {
			t.Errorf("%s: Incorrect number of segments: got %d, wanted %d; set contents:\n%v", test.name, i, len(test.final), &s)
		}
	}
}

func TestMutateRange(t *testing.T) {
	tests := []struct {
		name      string
		initial   []FlatSegment
		increment Range
		final     []FlatSegment
	}{
		{
			name:      "MutateRange no-op in empty set",
			increment: Range{100, 200},
		},
		{
			name: "MutateRange modifies existing segment",
			initial: []FlatSegment{
				{100, 200, 0},
			},
			increment: Range{100, 200},
			final: []FlatSegment{
				{100, 200, 1},
			},
		},
		{
			name: "MutateRange splits segments",
			initial: []FlatSegment{
				{50, 150, 0},
				{150, 250, 2},
			},
			increment: Range{100, 200},
			final: []FlatSegment{
				{50, 100, 0},
				{100, 150, 1},
				{150, 200, 3},
				{200, 250, 2},
			},
		},
		{
			name: "MutateRange merges compatible segments",
			initial: []FlatSegment{
				{0, 100, 1},
				{100, 200, 0},
				{200, 300, 1},
			},
			increment: Range{100, 200},
			final: []FlatSegment{
				{0, 300, 1},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var s Set
			if err := s.ImportSlice(test.initial); err != nil {
				t.Fatalf("Failed to import initial set: %v", err)
			}
			s.MutateRange(test.increment, func(seg Iterator) bool {
				(*seg.ValuePtr())++
				return true
			})
			if got := s.ExportSlice(); !slices.Equal(got, test.final) {
				t.Errorf("Set mismatch after mutation: got %v, wanted %v", got, test.final)
			}
		})
	}
}

func TestImportSliceInvalid(t *testing.T) {
	var nonEmpty Set
	nonEmpty.InsertWithoutMergingRange(Range{Start: 0, End: 10}, 1)
	for _, in := range [][]FlatSegment{nil, {{Start: 20, End: 30, Value: 2}}} {
		if err := nonEmpty.ImportSlice(in); err == nil {
			t.Fatalf("ImportSlice(%v) into non-empty Set succeeded, want error", in)
		}
	}
	if got, want := nonEmpty.ExportSlice(), []FlatSegment{{Start: 0, End: 10, Value: 1}}; !slices.Equal(got, want) {
		t.Fatalf("non-empty Set modified on error: got %v, want %v", got, want)
	}

	minKey := gapSetFunctions{}.MinKey()
	maxKey := gapSetFunctions{}.MaxKey()
	for _, tc := range []struct {
		name    string
		fs      []gapFlatSegment
		wantErr string
	}{
		{name: "zero_length", fs: []gapFlatSegment{{Start: 10, End: 10, Value: 1}}, wantErr: "invalid segment range"},
		{name: "inverted", fs: []gapFlatSegment{{Start: 20, End: 10, Value: 1}}, wantErr: "invalid segment range"},
		{name: "below_min_key", fs: []gapFlatSegment{{Start: minKey - 1, End: 5, Value: 1}}, wantErr: "out of bounds"},
		{name: "above_max_key", fs: []gapFlatSegment{{Start: 10, End: maxKey + 1, Value: 1}}, wantErr: "out of bounds"},
		{name: "overlapping", fs: []gapFlatSegment{{Start: 0, End: 10, Value: 1}, {Start: 5, End: 15, Value: 2}}, wantErr: "overlaps"},
		{name: "unsorted", fs: []gapFlatSegment{{Start: 0, End: 10, Value: 1}, {Start: 20, End: 30, Value: 2}, {Start: 10, End: 20, Value: 3}}, wantErr: "overlaps"},
		{name: "invalid_after_valid_prefix", fs: []gapFlatSegment{{Start: 0, End: 10, Value: 1}, {Start: 10, End: 20, Value: 2}, {Start: 30, End: 25, Value: 3}}, wantErr: "invalid segment range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gs gapSet
			if err := gs.ImportSlice(tc.fs); err == nil {
				t.Fatalf("ImportSlice(%v) succeeded, want error containing %q", tc.fs, tc.wantErr)
			} else if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ImportSlice(%v) error = %q, want substring %q", tc.fs, err, tc.wantErr)
			}
			if !gs.IsEmpty() {
				t.Fatalf("gapSet mutated on ImportSlice error: %v", &gs)
			}
		})
	}

	var signed Set
	if err := signed.ImportSlice([]FlatSegment{{Start: -10, End: setFunctions{}.MaxKey(), Value: 1}}); err == nil || !signed.IsEmpty() {
		t.Fatalf("signed length overflow: err=%v empty=%t, want error and empty", err, signed.IsEmpty())
	}
}

func TestImportSliceReimportAfterDrain(t *testing.T) {
	var drained Set
	var drainedGap gapSet
	for i := 0; i < 64; i++ {
		drained.InsertWithoutMergingRange(Range{Start: 2 * i, End: 2*i + 1}, i)
		drainedGap.InsertWithoutMergingRange(Range{Start: 2 * i, End: 2*i + 1}, i)
	}
	for seg := drained.FirstSegment(); seg.Ok(); seg = drained.Remove(seg).NextSegment() {
	}
	for seg := drainedGap.FirstSegment(); seg.Ok(); seg = drainedGap.Remove(seg).NextSegment() {
	}
	reimport := make([]FlatSegment, 36)
	reimportGap := make([]gapFlatSegment, 36)
	for i := range reimport {
		reimport[i] = FlatSegment{Start: 4 * i, End: 4*i + 2, Value: i + 1}
		reimportGap[i] = gapFlatSegment{Start: 4 * i, End: 4*i + 2, Value: i + 1}
	}
	if err := drained.ImportSlice(reimport); err != nil {
		t.Fatalf("Set.ImportSlice after Remove drain failed: %v", err)
	}
	if err := drained.checkBTreeInvariants(); err != nil {
		t.Fatalf("reimported Set B-tree invariant failed: %v", err)
	}
	if got := drained.ExportSlice(); !slices.Equal(got, reimport) {
		t.Fatalf("reimported Set mismatch: got %v, want %v", got, reimport)
	}
	if err := drainedGap.ImportSlice(reimportGap); err != nil {
		t.Fatalf("gapSet.ImportSlice after Remove drain failed: %v", err)
	}
	if err := drainedGap.checkBTreeInvariants(); err != nil {
		t.Fatalf("reimported gapSet invariant failed: %v", err)
	}
	if got := drainedGap.ExportSlice(); !slices.Equal(got, reimportGap) {
		t.Fatalf("reimported gapSet mismatch: got %v, want %v", got, reimportGap)
	}
}

func TestImportSliceGapBoundaries(t *testing.T) {
	minKey := gapSetFunctions{}.MinKey()
	maxKey := gapSetFunctions{}.MaxKey()
	var boundary gapSet
	if err := boundary.ImportSlice([]gapFlatSegment{
		{Start: minKey, End: minKey + 10, Value: 1},
		{Start: 0, End: 10, Value: 2},
		{Start: maxKey - 10, End: maxKey, Value: 3},
	}); err != nil {
		t.Fatalf("boundary ImportSlice failed: %v", err)
	}
	if err := boundary.checkBTreeInvariants(); err != nil {
		t.Fatalf("boundary checkBTreeInvariants failed: %v", err)
	}
	if got := boundary.FirstLargeEnoughGap(10); !got.Ok() {
		t.Fatalf("FirstLargeEnoughGap(10) = terminal, want [%d, 0)", minKey+10)
	} else if got.Range() != (Range{Start: minKey + 10, End: 0}) {
		t.Fatalf("FirstLargeEnoughGap(10) = %v, want [%d, 0)", got.Range(), minKey+10)
	}
	if got := boundary.LastLargeEnoughGap(10); !got.Ok() {
		t.Fatalf("LastLargeEnoughGap(10) = terminal, want [10, %d)", maxKey-10)
	} else if got.Range() != (Range{Start: 10, End: maxKey - 10}) {
		t.Fatalf("LastLargeEnoughGap(10) = %v, want [10, %d)", got.Range(), maxKey-10)
	}

	var full gapSet
	if err := full.ImportSlice([]gapFlatSegment{{Start: minKey, End: maxKey, Value: 1}}); err != nil {
		t.Fatalf("full ImportSlice failed: %v", err)
	}
	if err := full.checkBTreeInvariants(); err != nil || full.FirstLargeEnoughGap(1).Ok() {
		t.Fatalf("full gapSet invalid: invariantErr=%v gap=%v", err, full.FirstLargeEnoughGap(1))
	}
}

func TestImportSliceSizesAndInvariants(t *testing.T) {
	sizes := make([]int, 0, 46)
	for n := 0; n <= 40; n++ {
		sizes = append(sizes, n)
	}
	sizes = append(sizes, 215, 216, 1295, 1296, 4096)
	for _, n := range sizes {
		fs := make([]FlatSegment, n)
		gfs := make([]gapFlatSegment, n)
		pos := 0
		for i := 0; i < n; i++ {
			start, end := pos, pos+5
			val := start + valueOffset
			fs[i] = FlatSegment{Start: start, End: end, Value: val}
			gfs[i] = gapFlatSegment{Start: start, End: end, Value: val}
			gap := 2 * (1 + i%3)
			if i == (2*n)/3 {
				gap = 9
			}
			pos = end + gap
		}

		var s Set
		if err := s.ImportSlice(fs); err != nil {
			t.Fatalf("n=%d: Set.ImportSlice failed: %v", n, err)
		}
		if err := s.checkBTreeInvariants(); err != nil {
			t.Fatalf("n=%d: B-tree invariant failed: %v", n, err)
		}
		if err := s.segmentTestCheck(n, validate); err != nil {
			t.Fatalf("n=%d: Set.segmentTestCheck failed: %v", n, err)
		}
		if got := s.ExportSlice(); !slices.Equal(got, fs) {
			t.Fatalf("n=%d: Set round-trip mismatch: got %v, want %v", n, got, fs)
		}

		var gs gapSet
		if err := gs.ImportSlice(gfs); err != nil {
			t.Fatalf("n=%d: gapSet.ImportSlice failed: %v", n, err)
		}
		if err := gs.checkBTreeInvariants(); err != nil {
			t.Fatalf("n=%d: gapSet invariant failed: %v", n, err)
		}
		if err := gs.segmentTestCheck(n, validate); err != nil {
			t.Fatalf("n=%d: gapSet.segmentTestCheck failed: %v", n, err)
		}
		if n >= 6 {
			target := (2 * n) / 3
			want := Range{Start: gfs[target].End, End: gfs[target+1].Start}
			if got := gs.LowerBoundGap(gfs[0].End).NextLargeEnoughGap(9); !got.Ok() {
				t.Fatalf("n=%d: NextLargeEnoughGap(9) = terminal, want %v", n, want)
			} else if got.Range() != want {
				t.Fatalf("n=%d: NextLargeEnoughGap(9) = %v, want %v", n, got.Range(), want)
			}
			if got := gs.LowerBoundGap(gfs[n-1].End).PrevLargeEnoughGap(9); !got.Ok() {
				t.Fatalf("n=%d: PrevLargeEnoughGap(9) = terminal, want %v", n, want)
			} else if got.Range() != want {
				t.Fatalf("n=%d: PrevLargeEnoughGap(9) = %v, want %v", n, got.Range(), want)
			}
		}
	}
}

func TestImportSliceAdjacentEqualValues(t *testing.T) {
	const (
		adjN      = 64
		sharedVal = 42
	)
	adjFS := make([]FlatSegment, adjN)
	adjGFS := make([]gapFlatSegment, adjN)
	minKey := gapSetFunctions{}.MinKey()
	maxKey := gapSetFunctions{}.MaxKey()
	step := (maxKey - minKey) / adjN
	for i := 0; i < adjN; i++ {
		adjFS[i] = FlatSegment{Start: i * 5, End: (i + 1) * 5, Value: sharedVal}
		start := minKey + i*step
		end := start + step
		if i == adjN-1 {
			end = maxKey
		}
		adjGFS[i] = gapFlatSegment{Start: start, End: end, Value: sharedVal}
	}
	var adjSet Set
	if err := adjSet.ImportSlice(adjFS); err != nil {
		t.Fatalf("adjacent Set.ImportSlice failed: %v", err)
	}
	if err := adjSet.checkBTreeInvariants(); err != nil {
		t.Fatalf("adjacent Set B-tree invariant failed: %v", err)
	}
	if got := adjSet.ExportSlice(); !slices.Equal(got, adjFS) {
		t.Fatalf("adjacent Set round-trip mismatch: got %v, want %v", got, adjFS)
	}
	var adjGap gapSet
	if err := adjGap.ImportSlice(adjGFS); err != nil {
		t.Fatalf("adjacent full-span gapSet.ImportSlice failed: %v", err)
	}
	if err := adjGap.checkBTreeInvariants(); err != nil {
		t.Fatalf("adjacent full-span gapSet invariant failed: %v", err)
	}
	if got := adjGap.ExportSlice(); !slices.Equal(got, adjGFS) {
		t.Fatalf("adjacent full-span gapSet round-trip mismatch: got %v, want %v", got, adjGFS)
	}
	if adjGap.FirstLargeEnoughGap(1).Ok() {
		t.Fatalf("adjacent full-span gapSet unexpectedly reported gap %v", adjGap.FirstLargeEnoughGap(1).Range())
	}
}

func TestImportSliceUnsignedMinDegree10(t *testing.T) {
	for _, invalid := range [][]uint64GapFlatSegment{
		{{Start: 10, End: 10, Value: 1}},
		{{Start: 20, End: 10, Value: 1}},
		{{Start: ^uint64(0), End: 1, Value: 1}},
		{{Start: 0, End: 10, Value: 1}, {Start: 5, End: 15, Value: 2}},
	} {
		var s uint64GapSet
		if err := s.ImportSlice(invalid); err == nil || !s.IsEmpty() {
			t.Fatalf("ImportSlice(%v): err=%v empty=%t, want error and empty", invalid, err, s.IsEmpty())
		}
	}

	for _, n := range []int{1, 19, 20, 399, 400, 500} {
		fs := make([]uint64GapFlatSegment, n)
		for i := 0; i < n; i++ {
			start := uint64(i) * 16
			fs[i] = uint64GapFlatSegment{Start: start, End: start + 8, Value: i}
		}
		fs[n-1] = uint64GapFlatSegment{Start: ^uint64(0) - 8, End: ^uint64(0), Value: n - 1}
		var s uint64GapSet
		if err := s.ImportSlice(fs); err != nil {
			t.Fatalf("n=%d: uint64GapSet.ImportSlice failed: %v", n, err)
		}
		if err := s.checkBTreeInvariants(); err != nil {
			t.Fatalf("n=%d: uint64GapSet invariant failed: %v", n, err)
		}
		if got := s.ExportSlice(); !slices.Equal(got, fs) {
			t.Fatalf("n=%d: uint64GapSet round-trip mismatch: got %v, want %v", n, got, fs)
		}
		if n >= 2 {
			wantGap := uint64Range{Start: fs[n-2].End, End: fs[n-1].Start}
			if got := s.FirstLargeEnoughGap(16); !got.Ok() {
				t.Fatalf("n=%d: FirstLargeEnoughGap(16) = terminal, want %v", n, wantGap)
			} else if got.Range() != wantGap {
				t.Fatalf("n=%d: FirstLargeEnoughGap(16) = %v, want %v", n, got.Range(), wantGap)
			}
		}
	}
}

func TestImportSlicePostImportMutations(t *testing.T) {
	const n = 215
	fs := make([]FlatSegment, n)
	gfs := make([]gapFlatSegment, n)
	var ref Set
	var refGap gapSet
	for i := 0; i < n; i++ {
		r := Range{Start: 4 * i, End: 4*i + 2}
		v := r.Start + valueOffset
		fs[i] = FlatSegment{Start: r.Start, End: r.End, Value: v}
		gfs[i] = gapFlatSegment{Start: r.Start, End: r.End, Value: v}
		ref.InsertWithoutMergingRange(r, v)
		refGap.InsertWithoutMergingRange(r, v)
	}

	var s Set
	var gs gapSet
	if err := s.ImportSlice(fs); err != nil {
		t.Fatalf("Set.ImportSlice: %v", err)
	}
	if err := gs.ImportSlice(gfs); err != nil {
		t.Fatalf("gapSet.ImportSlice: %v", err)
	}

	rng := rand.New(rand.NewSource(7))
	for _, i := range rng.Perm(n) {
		r := Range{Start: 4*i + 2, End: 4*i + 3}
		v := r.Start + valueOffset
		s.InsertWithoutMergingRange(r, v)
		ref.InsertWithoutMergingRange(r, v)
		gs.InsertWithoutMergingRange(r, v)
		refGap.InsertWithoutMergingRange(r, v)
	}
	mergeRange := Range{Start: 4*n - 1, End: 4*n + 1}
	mergeVal := 4*n - 2 + valueOffset
	s.InsertRange(mergeRange, mergeVal)
	ref.InsertRange(mergeRange, mergeVal)
	gs.InsertRange(mergeRange, mergeVal)
	refGap.InsertRange(mergeRange, mergeVal)
	if seg := gs.FindSegment(4*n - 1); !seg.Ok() {
		t.Fatalf("gapSet.FindSegment(%d) = terminal, want merged segment", 4*n-1)
	} else if seg.Range() != (Range{Start: 4*n - 2, End: 4*n + 1}) {
		t.Fatalf("gapSet.InsertRange did not merge: got %v", seg.Range())
	}
	for _, i := range rng.Perm(n)[:n/2] {
		s.Remove(s.FindSegment(4 * i))
		ref.Remove(ref.FindSegment(4 * i))
		gs.Remove(gs.FindSegment(4 * i))
		refGap.Remove(refGap.FindSegment(4 * i))
	}

	if err := s.checkBTreeInvariants(); err != nil {
		t.Fatalf("Set B-tree invariant failed after mutations: %v", err)
	}
	if got, want := s.ExportSlice(), ref.ExportSlice(); !slices.Equal(got, want) {
		t.Fatalf("Set diverged from reference after mutations: got %v, want %v", got, want)
	}
	if err := gs.checkBTreeInvariants(); err != nil {
		t.Fatalf("gapSet invariant failed after mutations: %v", err)
	}
	if got, want := gs.ExportSlice(), refGap.ExportSlice(); !slices.Equal(got, want) {
		t.Fatalf("gapSet diverged from reference after mutations: got %v, want %v", got, want)
	}
	for seg := s.FirstSegment(); seg.Ok(); seg = s.Remove(seg).NextSegment() {
	}
	if !s.IsEmpty() {
		t.Fatalf("Set not empty after removing all segments")
	}
	for seg := gs.FirstSegment(); seg.Ok(); seg = gs.Remove(seg).NextSegment() {
	}
	if !gs.IsEmpty() {
		t.Fatalf("gapSet not empty after removing all segments")
	}
}

func benchmarkAddSequential(b *testing.B, size int) {
	for n := 0; n < b.N; n++ {
		var s Set
		for i := 0; i < size; i++ {
			s.InsertWithoutMergingRange(Range{i, i + 1}, i)
		}
	}
}

func benchmarkAddRandom(b *testing.B, size int) {
	order := rand.Perm(size)

	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		var s Set
		for _, i := range order {
			s.InsertWithoutMergingRange(Range{i, i + 1}, i)
		}
	}
}

func benchmarkFindSequential(b *testing.B, size int) {
	var s Set
	for i := 0; i < size; i++ {
		s.InsertWithoutMergingRange(Range{i, i + 1}, i)
	}

	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		for i := 0; i < size; i++ {
			if seg := s.FindSegment(i); !seg.Ok() {
				b.Fatalf("Failed to find segment %d", i)
			}
		}
	}
}

func benchmarkFindRandom(b *testing.B, size int) {
	var s Set
	for i := 0; i < size; i++ {
		s.InsertWithoutMergingRange(Range{i, i + 1}, i)
	}
	order := rand.Perm(size)

	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		for _, i := range order {
			if si := s.FindSegment(i); !si.Ok() {
				b.Fatalf("Failed to find segment %d", i)
			}
		}
	}
}

func benchmarkIteration(b *testing.B, size int) {
	var s Set
	for i := 0; i < size; i++ {
		s.InsertWithoutMergingRange(Range{i, i + 1}, i)
	}

	b.ResetTimer()
	var count uint64
	for n := 0; n < b.N; n++ {
		for seg := s.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			count++
		}
	}
	if got, want := count, uint64(size)*uint64(b.N); got != want {
		b.Fatalf("Iterated wrong number of segments: got %d, wanted %d", got, want)
	}
}

func benchmarkAddFindRemoveSequential(b *testing.B, size int) {
	for n := 0; n < b.N; n++ {
		var s Set
		for i := 0; i < size; i++ {
			s.InsertWithoutMergingRange(Range{i, i + 1}, i)
		}
		for i := 0; i < size; i++ {
			seg := s.FindSegment(i)
			if !seg.Ok() {
				b.Fatalf("Failed to find segment %d", i)
			}
			s.Remove(seg)
		}
		if !s.IsEmpty() {
			b.Fatalf("Set not empty after all removals:\n%v", &s)
		}
	}
}

func benchmarkAddFindRemoveRandom(b *testing.B, size int) {
	order := rand.Perm(size)

	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		var s Set
		for _, i := range order {
			s.InsertWithoutMergingRange(Range{i, i + 1}, i)
		}
		for _, i := range order {
			seg := s.FindSegment(i)
			if !seg.Ok() {
				b.Fatalf("Failed to find segment %d", i)
			}
			s.Remove(seg)
		}
		if !s.IsEmpty() {
			b.Fatalf("Set not empty after all removals:\n%v", &s)
		}
	}
}

// Although we don't generally expect our segment sets to get this big, they're
// useful for emulating the effect of cache pressure.
var testSizes = []struct {
	desc string
	size int
}{
	{"64", 1 << 6},
	{"256", 1 << 8},
	{"1K", 1 << 10},
	{"4K", 1 << 12},
	{"16K", 1 << 14},
	{"64K", 1 << 16},
}

func BenchmarkAddSequential(b *testing.B) {
	for _, test := range testSizes {
		b.Run(test.desc, func(b *testing.B) {
			benchmarkAddSequential(b, test.size)
		})
	}
}

func BenchmarkAddRandom(b *testing.B) {
	for _, test := range testSizes {
		b.Run(test.desc, func(b *testing.B) {
			benchmarkAddRandom(b, test.size)
		})
	}
}

func BenchmarkFindSequential(b *testing.B) {
	for _, test := range testSizes {
		b.Run(test.desc, func(b *testing.B) {
			benchmarkFindSequential(b, test.size)
		})
	}
}

func BenchmarkFindRandom(b *testing.B) {
	for _, test := range testSizes {
		b.Run(test.desc, func(b *testing.B) {
			benchmarkFindRandom(b, test.size)
		})
	}
}

func BenchmarkIteration(b *testing.B) {
	for _, test := range testSizes {
		b.Run(test.desc, func(b *testing.B) {
			benchmarkIteration(b, test.size)
		})
	}
}

func BenchmarkAddFindRemoveSequential(b *testing.B) {
	for _, test := range testSizes {
		b.Run(test.desc, func(b *testing.B) {
			benchmarkAddFindRemoveSequential(b, test.size)
		})
	}
}

func BenchmarkAddFindRemoveRandom(b *testing.B) {
	for _, test := range testSizes {
		b.Run(test.desc, func(b *testing.B) {
			benchmarkAddFindRemoveRandom(b, test.size)
		})
	}
}

func BenchmarkImportSlice(b *testing.B) {
	for _, size := range []int{0, 1, 5, 64, 1024, 4096, 16384} {
		fs := make([]FlatSegment, size)
		gfs := make([]gapFlatSegment, size)
		for i := 0; i < size; i++ {
			fs[i] = FlatSegment{Start: 2 * i, End: 2*i + 1, Value: i}
			gfs[i] = gapFlatSegment{Start: 2 * i, End: 2*i + 1, Value: i}
		}
		b.Run(fmt.Sprintf("Set/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var s Set
				if err := s.ImportSlice(fs); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("GapSet/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var s gapSet
				if err := s.ImportSlice(gfs); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkImportSliceThenInsert(b *testing.B) {
	const size = 4096
	const inserts = 512
	fs := make([]FlatSegment, size)
	gfs := make([]gapFlatSegment, size)
	for i := 0; i < size; i++ {
		fs[i] = FlatSegment{Start: 4 * i, End: 4*i + 1, Value: i}
		gfs[i] = gapFlatSegment{Start: 4 * i, End: 4*i + 1, Value: i}
	}
	order := rand.New(rand.NewSource(1)).Perm(size)[:inserts]
	b.Run("Set", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			var s Set
			if err := s.ImportSlice(fs); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			for _, idx := range order {
				s.InsertWithoutMergingRange(Range{Start: 4*idx + 2, End: 4*idx + 3}, idx)
			}
		}
	})
	b.Run("GapSet", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			var s gapSet
			if err := s.ImportSlice(gfs); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			for _, idx := range order {
				s.InsertWithoutMergingRange(Range{Start: 4*idx + 2, End: 4*idx + 3}, idx)
			}
		}
	})
}
