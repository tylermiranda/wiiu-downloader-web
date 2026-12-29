package catalog

import (
	"testing"

	wiiudownloader "github.com/Xpl0itU/WiiUDownloader"
)

func TestCatalogLoadsBundledAndSearches(t *testing.T) {
	dir := t.TempDir()
	cat, err := New(dir)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if cat.Count() < 2000 {
		t.Fatalf("expected >2000 titles in bundled catalog, got %d", cat.Count())
	}

	// Verify wiiudownloader.TitleDatabase was synced
	if len(wiiudownloader.TitleDatabase) < 2000 {
		t.Fatalf("expected wiiudownloader.TitleDatabase populated, got %d", len(wiiudownloader.TitleDatabase))
	}

	res := cat.Search(SearchParams{
		Query:    "Mario Kart",
		Region:   "usa",
		Category: "game",
		Page:     1,
		Limit:    20,
	})
	if res.Total == 0 {
		t.Fatalf("expected Mario Kart USA game results, got 0")
	}

	// Find Mario Kart 8 USA and verify related Update / DLC suggestions
	mk8, _, ok := cat.GetByHex("000500001010EC00")
	if !ok {
		t.Fatalf("expected Mario Kart 8 USA (000500001010EC00) in catalog")
	}
	related := cat.Related(mk8.TitleIDNum)
	if len(related) == 0 {
		t.Fatalf("expected related update/DLC for Mario Kart 8 USA")
	}

	// Reload from cached titles.json
	cat2, err := New(dir)
	if err != nil {
		t.Fatalf("New() from cache failed: %v", err)
	}
	_, source, _ := cat2.Meta()
	if source != "cached" {
		t.Errorf("expected second load source=cached, got %q", source)
	}
	if cat2.Count() != cat.Count() {
		t.Errorf("cached count %d != bundled count %d", cat2.Count(), cat.Count())
	}
}

func TestCatalogMetadataMultiplayerAndSorting(t *testing.T) {
	cat, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	// Verify Mario Kart 8 USA metadata hydration
	mk8, _, ok := cat.GetByHex("000500001010EC00")
	if !ok {
		t.Fatalf("Mario Kart 8 USA missing")
	}
	if mk8.Rating < 80 || mk8.ReleaseDate == "" || !mk8.Multiplayer || mk8.LocalPlayers < 4 || mk8.OnlinePlayers < 2 {
		t.Fatalf("expected hydrated Mario Kart 8 metadata, got rating=%d date=%q local=%d online=%d mp=%v",
			mk8.Rating, mk8.ReleaseDate, mk8.LocalPlayers, mk8.OnlinePlayers, mk8.Multiplayer)
	}
	if mk8.GameTDBID == "" || mk8.ReadURL == "" || mk8.VideoURL == "" {
		t.Fatalf("expected ReadURL/VideoURL/GameTDBID populated, got %+v", mk8)
	}

	// Multiplayer filters
	mp4 := cat.Search(SearchParams{Region: "usa", Category: "game", Multiplayer: "4p", Page: 1, Limit: 100})
	if mp4.Total == 0 {
		t.Fatalf("expected 4p multiplayer games > 0")
	}
	for _, it := range mp4.Items {
		if it.LocalPlayers < 4 {
			t.Fatalf("4p filter returned title %q with local_players=%d", it.Name, it.LocalPlayers)
		}
	}

	mpOnline := cat.Search(SearchParams{Region: "usa", Category: "game", Multiplayer: "online", Page: 1, Limit: 50})
	if mpOnline.Total == 0 {
		t.Fatalf("expected online multiplayer games > 0")
	}
	for _, it := range mpOnline.Items {
		if it.OnlinePlayers < 2 {
			t.Fatalf("online filter returned title %q with online_players=%d", it.Name, it.OnlinePlayers)
		}
	}

	// Rating sort (desc & asc) must both keep unrated (rating == 0) at the bottom
	for _, dir := range []string{"desc", "asc"} {
		res := cat.Search(SearchParams{Region: "usa", Category: "game", Sort: "rating", Dir: dir, Page: 1, Limit: 200})
		if len(res.Items) < 10 {
			t.Fatalf("expected rated items for rating %s", dir)
		}
		seenUnrated := false
		for i, it := range res.Items {
			if it.Rating == 0 {
				seenUnrated = true
				continue
			}
			if seenUnrated {
				t.Fatalf("rating %s: rated item %q (%d) appeared after unrated item at index %d", dir, it.Name, it.Rating, i)
			}
			if i > 0 && res.Items[i-1].Rating > 0 {
				prev := res.Items[i-1].Rating
				if dir == "desc" && it.Rating > prev {
					t.Fatalf("rating desc out of order: %d after %d", it.Rating, prev)
				}
				if dir == "asc" && it.Rating < prev {
					t.Fatalf("rating asc out of order: %d after %d", it.Rating, prev)
				}
			}
		}
	}

	// Release date sort (desc & asc) must keep undated ("") at the bottom
	for _, dir := range []string{"desc", "asc"} {
		res := cat.Search(SearchParams{Region: "usa", Category: "game", Sort: "release_date", Dir: dir, Page: 1, Limit: 200})
		if len(res.Items) < 10 || res.Items[0].ReleaseDate == "" {
			t.Fatalf("expected dated items first for release_date %s", dir)
		}
		for i := 1; i < len(res.Items); i++ {
			a, b := res.Items[i-1].ReleaseDate, res.Items[i].ReleaseDate
			if a == "" && b != "" {
				t.Fatalf("release_date %s: dated item appeared after undated", dir)
			}
			if a != "" && b != "" {
				if dir == "desc" && b > a {
					t.Fatalf("release_date desc out of order: %q after %q", b, a)
				}
				if dir == "asc" && b < a {
					t.Fatalf("release_date asc out of order: %q after %q", b, a)
				}
			}
		}
	}

	// ExcludeTitleIDs hides owned title
	excl := map[string]struct{}{mk8.TitleID: {}}
	resExcl := cat.Search(SearchParams{Query: "Mario Kart 8", Region: "usa", Category: "game", ExcludeTitleIDs: excl, Page: 1, Limit: 20})
	for _, it := range resExcl.Items {
		if it.TitleID == mk8.TitleID {
			t.Fatalf("ExcludeTitleIDs failed to hide Mario Kart 8")
		}
	}

	// Native Wii U only filter (vc="wiiu") excludes all Virtual Console / Wii titles
	wiiuOnly := cat.Search(SearchParams{Region: "usa", Category: "game", VCPlatform: "wiiu", Page: 1, Limit: 200})
	vcOnly := cat.Search(SearchParams{Region: "usa", Category: "game", VCPlatform: "any", Page: 1, Limit: 10})
	allGames := cat.Search(SearchParams{Region: "usa", Category: "game", Page: 1, Limit: 10})
	if wiiuOnly.Total == 0 || vcOnly.Total == 0 || wiiuOnly.Total+vcOnly.Total != allGames.Total {
		t.Fatalf("expected wiiu(%d) + vc(%d) == all(%d)", wiiuOnly.Total, vcOnly.Total, allGames.Total)
	}
	for _, it := range wiiuOnly.Items {
		if it.VCPlatform != "" {
			t.Fatalf("vc=wiiu returned VC title %q (%s)", it.Name, it.VCPlatform)
		}
	}
}
