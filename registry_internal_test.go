package di

import (
	"reflect"
	"slices"
	"strconv"
	"testing"
)

// The next batch must not append into a published group's spare capacity.
func TestFreezePreservesGroupStorage(t *testing.T) {
	s := New()
	for i := range 3 {
		s.Value(i).Group()
	}
	s.st.freeze()
	k := key{t: reflect.TypeFor[int]()}
	first := s.st.reg.Load().groups[k]
	s.Value(3).Group()
	if got := s.All[int](); !slices.Equal(got, []int{0, 1, 2, 3}) {
		t.Fatalf("group = %v", got)
	}
	if &first[0] == &s.st.reg.Load().groups[k][0] {
		t.Error("the second batch reused published storage")
	}
}

// Registration and one commit, without resolving the members.
func BenchmarkGroupBatch(b *testing.B) {
	for _, size := range []int{64, 512, 2048} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s := New()
				for i := range size {
					s.Value(i).Group()
				}
				s.st.freeze()
			}
		})
	}
}
