package bitmapx

import "github.com/RoaringBitmap/roaring/v2"

// Source is anything that can be iterated in ascending order. *roaring.Bitmap is a Source,
// as is Union.
type Source interface {
	Iterator() roaring.IntPeekable
}

// bitmapOf makes nil sources and nil bitmaps empty.
func bitmapOf(s Source) Source {
	if s == nil {
		return roaring.New()
	}

	if b, ok := s.(*roaring.Bitmap); ok {
		return Lazy(b)
	}

	return s
}

// Intersection iterates, in ascending order, the values present in every source given to it
// without building the intersection. use Excluding to also skip the values of another source.
type Intersection struct {
	its     []roaring.IntPeekable
	exclude roaring.IntPeekable
	started bool
	ok      bool
	next    uint32
}

// Intersect returns a lazy iterator over the values that are in all of the sources.
func Intersect(srcs ...Source) *Intersection {
	i := &Intersection{its: make([]roaring.IntPeekable, 0, len(srcs))}
	for _, s := range srcs {
		i.its = append(i.its, bitmapOf(s).Iterator())
	}
	return i
}

// Excluding skips the values that are in s, nil excludes nothing. must be called before iterating.
func (t *Intersection) Excluding(s Source) *Intersection {
	if b, ok := s.(*roaring.Bitmap); (ok && b == nil) || s == nil {
		return t
	}

	t.exclude = s.Iterator()
	return t
}

func (t *Intersection) HasNext() bool {
	if !t.started {
		t.started = true
		t.advance()
	}

	return t.ok
}

func (t *Intersection) Next() uint32 {
	if !t.HasNext() {
		return 0
	}

	v := t.next
	t.advance()
	return v
}

// advance moves to the next value in every source and not in the excluded one.
// each iterator is moved up to the largest value any of them is at, until they all agree.
func (t *Intersection) advance() {
	t.ok = false
	if len(t.its) == 0 {
		return
	}

	for {
		var target uint32
		for _, it := range t.its {
			if !it.HasNext() {
				return
			}
			target = max(target, it.PeekNext())
		}

		agreed := true
		for _, it := range t.its {
			it.AdvanceIfNeeded(target)
			if !it.HasNext() {
				return
			}
			agreed = agreed && it.PeekNext() == target
		}

		if !agreed {
			continue
		}

		// consume the agreed value from all of them.
		for _, it := range t.its {
			it.Next()
		}

		if t.exclude != nil {
			t.exclude.AdvanceIfNeeded(target)
			if t.exclude.HasNext() && t.exclude.PeekNext() == target {
				continue
			}
		}

		t.next, t.ok = target, true
		return
	}
}

// Union is a Source of the values that are in any of the bitmaps, iterated without building the union.
type Union []*roaring.Bitmap

// Iterator returns a new iterator over the values in any of the bitmaps, each value once.
func (t Union) Iterator() roaring.IntPeekable {
	its := make([]roaring.IntPeekable, 0, len(t))
	for _, b := range t {
		its = append(its, Lazy(b).Iterator())
	}
	return &unionIterator{its: its}
}

type unionIterator struct {
	its []roaring.IntPeekable
}

func (t *unionIterator) HasNext() bool {
	for _, it := range t.its {
		if it.HasNext() {
			return true
		}
	}

	return false
}

func (t *unionIterator) PeekNext() uint32 {
	var (
		smallest uint32
		found    bool
	)

	for _, it := range t.its {
		if !it.HasNext() {
			continue
		}

		if v := it.PeekNext(); !found || v < smallest {
			smallest, found = v, true
		}
	}

	return smallest
}

func (t *unionIterator) Next() uint32 {
	v := t.PeekNext()

	// every iterator at the value moves on so it is only returned once.
	for _, it := range t.its {
		if it.HasNext() && it.PeekNext() == v {
			it.Next()
		}
	}

	return v
}

func (t *unionIterator) AdvanceIfNeeded(minval uint32) {
	for _, it := range t.its {
		it.AdvanceIfNeeded(minval)
	}
}
