package sort

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	fly "github.com/superfly/fly-go"
)

func region(name, code string) fly.Region {
	return fly.Region{Name: name, Code: code}
}

// Name order and code order disagree for several pairs here (Santiago/scl vs
// Sao Paulo/gru, Singapore/sin vs Santiago/scl), and two regions share a name.
func testRegions() []fly.Region {
	return []fly.Region{
		region("Amsterdam, Netherlands", "ams"),
		region("Ashburn, Virginia (US)", "iad"),
		region("Frankfurt, Germany", "fra"),
		region("Sao Paulo, Brazil", "gru"),
		region("Santiago, Chile", "scl"),
		region("Singapore, Singapore", "sin"),
		region("Tokyo, Japan", "nrt"),
		region("Tokyo, Japan", "hnd"),
	}
}

func wantOrder() []fly.Region {
	return []fly.Region{
		region("Amsterdam, Netherlands", "ams"),
		region("Ashburn, Virginia (US)", "iad"),
		region("Frankfurt, Germany", "fra"),
		region("Santiago, Chile", "scl"),
		region("Sao Paulo, Brazil", "gru"),
		region("Singapore, Singapore", "sin"),
		region("Tokyo, Japan", "hnd"),
		region("Tokyo, Japan", "nrt"),
	}
}

func permutations(in []fly.Region, f func([]fly.Region)) {
	var rec func(k int)
	a := slices.Clone(in)
	rec = func(k int) {
		if k == len(a) {
			f(slices.Clone(a))
			return
		}
		for i := k; i < len(a); i++ {
			a[k], a[i] = a[i], a[k]
			rec(k + 1)
			a[k], a[i] = a[i], a[k]
		}
	}
	rec(0)
}

func TestRegionsByNameAndCode_AnyInputOrder(t *testing.T) {
	want := wantOrder()

	reversed := slices.Clone(want)
	slices.Reverse(reversed)
	RegionsByNameAndCode(reversed)
	assert.Equal(t, want, reversed, "reversed input")

	n := 0
	permutations(testRegions(), func(p []fly.Region) {
		RegionsByNameAndCode(p)
		if !assert.Equal(t, want, p) {
			t.FailNow()
		}
		n++
	})
	assert.Equal(t, 40320, n)
}

func TestRegionsByNameAndCode_EqualNamesTieBreakByCode(t *testing.T) {
	regions := []fly.Region{region("Tokyo, Japan", "nrt"), region("Tokyo, Japan", "hnd")}
	RegionsByNameAndCode(regions)
	assert.Equal(t, []fly.Region{region("Tokyo, Japan", "hnd"), region("Tokyo, Japan", "nrt")}, regions)
}

// Every pair and triple must sort to the same result from any input order,
// which holds only if the comparator is a strict weak ordering over distinct
// (name, code) pairs.
func TestRegionsByNameAndCode_PairsAndTriplesAreOrderIndependent(t *testing.T) {
	rs := testRegions()
	ordered := func(a, b fly.Region) bool {
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Code < b.Code
	}

	for _, a := range rs {
		for _, b := range rs {
			x, y := []fly.Region{a, b}, []fly.Region{b, a}
			RegionsByNameAndCode(x)
			RegionsByNameAndCode(y)
			assert.Equal(t, x, y, "pair %v %v", a, b)
			assert.False(t, ordered(x[1], x[0]), "pair %v %v out of order", a, b)

			for _, c := range rs {
				var first []fly.Region
				permutations([]fly.Region{a, b, c}, func(p []fly.Region) {
					RegionsByNameAndCode(p)
					if first == nil {
						first = p
						return
					}
					assert.Equal(t, first, p, "triple %v %v %v", a, b, c)
				})
			}
		}
	}
}
