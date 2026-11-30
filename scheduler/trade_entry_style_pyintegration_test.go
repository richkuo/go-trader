//go:build pyintegration

package main

import (
	"path/filepath"
	"testing"
)

func TestCloseProfileCatalogSharesEntryStyles(t *testing.T) {
	t.Run("RealCatalogClassifiesSpotAndFuturesEntries", func(t *testing.T) {
		root, err := filepath.Abs("..")
		if err != nil {
			t.Fatal(err)
		}
		t.Chdir(root)
		cat, err := fetchOpenStrategyCatalog()
		if err != nil {
			t.Fatalf("real open catalog: %v", err)
		}
		futures, err := fetchFuturesOpenStyles()
		if err != nil {
			t.Fatalf("real futures styles: %v", err)
		}
		spot := 0
		for id, e := range cat.entries {
			if e.Futures {
				if style, ok := cat.styleFor("futures", id); !ok || futures[id] != style {
					t.Fatalf("futures entry %s style %q, close-profile view %q", id, style, futures[id])
				}
			}
			if e.Spot {
				spot++
				if style, ok := cat.styleFor("spot", id); !ok || !openStrategyStyles[style] {
					t.Fatalf("spot entry %s has no valid style (%q)", id, style)
				}
			}
		}
		if spot == 0 || len(futures) == 0 {
			t.Fatalf("catalog carried %d spot and %d futures entries", spot, len(futures))
		}
		reg, _ := useEntryStylesForTest(t, fetchOpenStrategyCatalog)
		_, done := reg.begin(nil)
		<-done
		for id, e := range cat.entries {
			if !e.Spot {
				continue
			}
			sc := StrategyConfig{ID: "spot-" + id, Type: "spot", Args: []string{id, "BTC/USDT", "1h", "--mode=paper"}}
			if got, _ := cat.styleFor("spot", id); reg.styleFor(sc) != got {
				t.Fatalf("snapshot style for %s = %q, want %q", id, reg.styleFor(sc), got)
			}
			break
		}
	})
}
