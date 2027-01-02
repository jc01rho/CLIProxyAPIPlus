package session

import (
	"fmt"
	"strconv"
	"testing"
	"time"
)

func BenchmarkMerklePrefixMatcherLookupSession(b *testing.B) {
	for _, total := range []int{64, 512, 2048} {
		b.Run(strconv.Itoa(total), func(b *testing.B) {
			matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
				TTL:       time.Hour,
				MaxGroups: total + 16,
			})
			var target string
			for i := 0; i < total; i++ {
				namespace := fmt.Sprintf("lcp:v1::openai::model-%d::caller", i%32)
				res := matcher.BindFingerprintsWithResult(namespace, []string{fmt.Sprintf("turn-%d", i)}, 1, fmt.Sprintf("auth-%d", i))
				if target == "" && i == total/2 {
					target = res.SessionID
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				authIDs, _, ok := matcher.LookupSession(target)
				if !ok || len(authIDs) == 0 {
					b.Fatal("lookup missed the bound session")
				}
			}
		})
	}
}
