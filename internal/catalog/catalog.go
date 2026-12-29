package catalog

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	wiiudownloader "github.com/Xpl0itU/WiiUDownloader"
	"github.com/tylermiranda/wiiu-downloader-web/internal/naming"
)

//go:embed bundled_db.txt
var bundledDBRaw []byte

//go:embed metadata.json
var metadataJSONRaw []byte

// TitleMetadata holds offline-enriched metadata built from GameTDB + Metacritic.
type TitleMetadata struct {
	GameTDBID     string   `json:"gametdb_id,omitempty"`
	ReleaseDate   string   `json:"release_date,omitempty"`
	Rating        int      `json:"rating,omitempty"`
	UserScore     float64  `json:"user_score,omitempty"`
	RatingSource  string   `json:"rating_source,omitempty"`
	LocalPlayers  int      `json:"local_players,omitempty"`
	OnlinePlayers int      `json:"online_players,omitempty"`
	Genre         string   `json:"genre,omitempty"`
	Developer     string   `json:"developer,omitempty"`
	Publisher     string   `json:"publisher,omitempty"`
	ESRB          string   `json:"esrb,omitempty"`
	Controllers   []string `json:"controllers,omitempty"`
	Synopsis      string   `json:"synopsis,omitempty"`
}

// TitleDTO is the API representation of a Wii U title entry.
type TitleDTO struct {
	TitleID       string   `json:"title_id"`
	TitleIDNum    uint64   `json:"title_id_num"`
	Name          string   `json:"name"`
	Region        string   `json:"region"`
	RegionMask    uint8    `json:"region_mask"`
	Category      string   `json:"category"`
	Kind          string   `json:"kind"`
	VCPlatform    string   `json:"vc_platform,omitempty"`
	Version       int      `json:"version"`
	GameTDBID     string   `json:"gametdb_id,omitempty"`
	ReleaseDate   string   `json:"release_date,omitempty"`
	Rating        int      `json:"rating,omitempty"`
	UserScore     float64  `json:"user_score,omitempty"`
	RatingSource  string   `json:"rating_source,omitempty"`
	LocalPlayers  int      `json:"local_players,omitempty"`
	OnlinePlayers int      `json:"online_players,omitempty"`
	Multiplayer   bool     `json:"multiplayer"`
	Genre         string   `json:"genre,omitempty"`
	Developer     string   `json:"developer,omitempty"`
	Publisher     string   `json:"publisher,omitempty"`
	ESRB          string   `json:"esrb,omitempty"`
	Controllers   []string `json:"controllers,omitempty"`
	Synopsis      string   `json:"synopsis,omitempty"`
	ReadURL       string   `json:"read_url"`
	VideoURL      string   `json:"video_url"`
}

// SearchParams configures catalog filtering, sorting & pagination.
type SearchParams struct {
	Query           string
	Region          string              // "all", "usa", "eur", "jpn"
	Category        string              // "all", "game", "update", "dlc", "demo"
	VCPlatform      string              // "", "any", or specific platform name ("NES", "SNES", "N64", "GBA", "DS", "Wii", etc.)
	Multiplayer     string              // "", "all", "any", "local", "4p", "online"
	Sort            string              // "", "name", "rating", "release_date"
	Dir             string              // "", "asc", "desc"
	ExcludeTitleIDs map[string]struct{} // optional uppercase 16-char hex Title IDs to hide
	Page            int
	Limit           int
}

// SearchResult is returned by Catalog.Search.
type SearchResult struct {
	Items          []TitleDTO     `json:"items"`
	Total          int            `json:"total"`
	Page           int            `json:"page"`
	Limit          int            `json:"limit"`
	TotalPages     int            `json:"total_pages"`
	CategoryCounts map[string]int `json:"category_counts"`
	VCPlatforms    []string       `json:"vc_platforms"`
	UpdatedAt      string         `json:"updated_at"`
	Source         string         `json:"source"`
}

type indexedTitle struct {
	entry      wiiudownloader.TitleEntry
	dto        TitleDTO
	nameLower  string
	tidLower   string
	catKey     string
	vcPlatform string
}

// Catalog holds the in-memory Wii U Title Database and syncs it with wiiudownloader.TitleDatabase.
type Catalog struct {
	mu        sync.RWMutex
	dataDir   string
	items     []indexedTitle
	byID      map[uint64]indexedTitle
	vcList    []string
	updatedAt time.Time
	source    string
}

// New initializes the catalog from cached titles.json in dataDir, falling back to
// the embedded verified snapshot.
func New(dataDir string) (*Catalog, error) {
	c := &Catalog{
		dataDir: dataDir,
		byID:    make(map[uint64]indexedTitle),
	}

	cachePath := filepath.Join(dataDir, "titles.json")
	if data, err := os.ReadFile(cachePath); err == nil && len(data) > 0 {
		var entries []wiiudownloader.TitleEntry
		if jsonErr := json.Unmarshal(data, &entries); jsonErr == nil && len(entries) > 0 {
			info, _ := os.Stat(cachePath)
			modTime := time.Now().UTC()
			if info != nil {
				modTime = info.ModTime().UTC()
			}
			c.install(entries, "cached", modTime)
			return c, nil
		}
	}

	entries, err := ParseTitleDBGo(bundledDBRaw)
	if err != nil {
		return nil, fmt.Errorf("parse bundled title db: %w", err)
	}
	c.install(entries, "bundled", time.Now().UTC())
	_ = c.saveCache(entries)
	return c, nil
}

var (
	metadataOnce sync.Once
	metadataMap  map[string]TitleMetadata
)

func loadEmbeddedMetadata() map[string]TitleMetadata {
	metadataOnce.Do(func() {
		metadataMap = make(map[string]TitleMetadata)
		if len(metadataJSONRaw) > 0 {
			_ = json.Unmarshal(metadataJSONRaw, &metadataMap)
		}
	})
	return metadataMap
}

func (c *Catalog) install(entries []wiiudownloader.TitleEntry, source string, ts time.Time) {
	metaIdx := loadEmbeddedMetadata()
	// Ensure every entry has VersionLatest if unset (0 in JSON from older exports or raw Go).
	normalized := make([]wiiudownloader.TitleEntry, len(entries))
	for i, e := range entries {
		if e.Version == 0 {
			e.Version = wiiudownloader.VersionLatest
		}
		normalized[i] = e
	}

	wiiudownloader.SetTitleDatabase(normalized)

	items := make([]indexedTitle, 0, len(normalized))
	byID := make(map[uint64]indexedTitle, len(normalized))
	vcSet := make(map[string]struct{})

	for _, e := range normalized {
		if e.Category == wiiudownloader.TITLE_CATEGORY_DISC {
			continue
		}
		tidHex := naming.FormatTitleID(e.TitleID)
		vc := wiiudownloader.VCPlatformForTitle(e.TitleID).String()
		if vc == "Unknown" || vc == "None" {
			vc = ""
		}
		if vc != "" {
			vcSet[vc] = struct{}{}
		}
		catKey := categoryKey(e.Category)
		meta := metaIdx[tidHex]
		readURL := "https://www.google.com/search?q=" + url.QueryEscape(e.Name+" Wii U game")
		if meta.GameTDBID != "" {
			readURL = "https://www.gametdb.com/WiiU/" + url.PathEscape(meta.GameTDBID)
		}
		videoURL := "https://www.youtube.com/results?search_query=" + url.QueryEscape(e.Name+" Wii U gameplay")
		var ctrls []string
		if len(meta.Controllers) > 0 {
			ctrls = append([]string(nil), meta.Controllers...)
		}
		dto := TitleDTO{
			TitleID:       tidHex,
			TitleIDNum:    e.TitleID,
			Name:          e.Name,
			Region:        wiiudownloader.GetFormattedRegion(e.Region),
			RegionMask:    e.Region,
			Category:      catKey,
			Kind:          wiiudownloader.GetFormattedKind(e.TitleID),
			VCPlatform:    vc,
			Version:       e.Version,
			GameTDBID:     meta.GameTDBID,
			ReleaseDate:   meta.ReleaseDate,
			Rating:        meta.Rating,
			UserScore:     meta.UserScore,
			RatingSource:  meta.RatingSource,
			LocalPlayers:  meta.LocalPlayers,
			OnlinePlayers: meta.OnlinePlayers,
			Multiplayer:   meta.LocalPlayers >= 2 || meta.OnlinePlayers >= 2,
			Genre:         meta.Genre,
			Developer:     meta.Developer,
			Publisher:     meta.Publisher,
			ESRB:          meta.ESRB,
			Controllers:   ctrls,
			Synopsis:      meta.Synopsis,
			ReadURL:       readURL,
			VideoURL:      videoURL,
		}
		it := indexedTitle{
			entry:      e,
			dto:        dto,
			nameLower:  strings.ToLower(e.Name),
			tidLower:   strings.ToLower(tidHex),
			catKey:     catKey,
			vcPlatform: vc,
		}
		items = append(items, it)
		if _, exists := byID[e.TitleID]; !exists {
			byID[e.TitleID] = it
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].nameLower != items[j].nameLower {
			return items[i].nameLower < items[j].nameLower
		}
		return items[i].dto.TitleID < items[j].dto.TitleID
	})

	vcList := make([]string, 0, len(vcSet))
	for k := range vcSet {
		vcList = append(vcList, k)
	}
	sort.Strings(vcList)

	c.mu.Lock()
	c.items = items
	c.byID = byID
	c.vcList = vcList
	c.updatedAt = ts
	c.source = source
	c.mu.Unlock()
}

func (c *Catalog) saveCache(entries []wiiudownloader.TitleEntry) error {
	if c.dataDir == "" {
		return nil
	}
	if err := os.MkdirAll(c.dataDir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	tmp := filepath.Join(c.dataDir, "titles.json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(c.dataDir, "titles.json"))
}

// RefreshFromUpstream fetches the latest database from napi.v10lator.de, caches it, and activates it.
func (c *Catalog) RefreshFromUpstream(ctx context.Context) (int, error) {
	entries, err := FetchRemoteTitleDB(ctx)
	if err != nil {
		return 0, err
	}
	if err := c.saveCache(entries); err != nil {
		return 0, err
	}
	c.install(entries, "remote", time.Now().UTC())
	return c.Count(), nil
}

// ImportRaw accepts either a Go db.go file or JSON array of TitleEntry.
func (c *Catalog) ImportRaw(data []byte) (int, error) {
	var entries []wiiudownloader.TitleEntry
	if err := json.Unmarshal(data, &entries); err != nil || len(entries) == 0 {
		var parseErr error
		entries, parseErr = ParseTitleDBGo(data)
		if parseErr != nil {
			return 0, fmt.Errorf("import failed (not valid titles.json or db.go): %w", parseErr)
		}
	}
	if err := c.saveCache(entries); err != nil {
		return 0, err
	}
	c.install(entries, "imported", time.Now().UTC())
	return c.Count(), nil
}

// Count returns total downloadable titles in the catalog.
func (c *Catalog) Count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.items)
}

// Meta returns catalog source and last updated timestamp.
func (c *Catalog) Meta() (count int, source string, updatedAt time.Time) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.items), c.source, c.updatedAt
}

// GetByHex looks up a title by its 16-character hex Title ID.
func (c *Catalog) GetByHex(tidHex string) (TitleDTO, wiiudownloader.TitleEntry, bool) {
	tid, err := ParseTitleIDHex(tidHex)
	if err != nil {
		return TitleDTO{}, wiiudownloader.TitleEntry{}, false
	}
	return c.GetByID(tid)
}

// GetByID looks up a title by numeric uint64 Title ID.
func (c *Catalog) GetByID(tid uint64) (TitleDTO, wiiudownloader.TitleEntry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	it, ok := c.byID[tid]
	if !ok {
		return TitleDTO{}, wiiudownloader.TitleEntry{}, false
	}
	return it.dto, it.entry, true
}

// Related finds matching Game / Update / DLC titles for a given Title ID.
func (c *Catalog) Related(tid uint64) []TitleDTO {
	c.mu.RLock()
	src, ok := c.byID[tid]
	c.mu.RUnlock()
	if !ok {
		return nil
	}

	targets := wiiudownloader.GetRelatedTypeTargets(wiiudownloader.GetTitleIDHigh(tid))
	if len(targets) == 0 {
		return nil
	}

	exclude := map[uint64]struct{}{tid: {}}
	var result []TitleDTO
	for _, targetHigh := range targets {
		if rel, found := wiiudownloader.FindRelatedTitleByHighAndLow(src.entry, targetHigh, exclude); found {
			exclude[rel.TitleID] = struct{}{}
			if dto, _, exists := c.GetByID(rel.TitleID); exists {
				result = append(result, dto)
			}
		}
	}
	return result
}

// Search filters and paginates the catalog.
func (c *Catalog) Search(p SearchParams) SearchResult {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if p.Page < 1 {
		p.Page = 1
	}
	if p.Limit < 1 {
		p.Limit = 60
	}
	if p.Limit > 200 {
		p.Limit = 200
	}

	q := strings.ToLower(strings.TrimSpace(p.Query))
	qHex := strings.ReplaceAll(q, "-", "")
	regionMask := parseRegionFilter(p.Region)
	catFilter := strings.ToLower(strings.TrimSpace(p.Category))
	vcFilter := strings.TrimSpace(p.VCPlatform)
	mpFilter := strings.ToLower(strings.TrimSpace(p.Multiplayer))
	sortBy := strings.ToLower(strings.TrimSpace(p.Sort))
	if sortBy == "" {
		sortBy = "name"
	}
	sortDir := strings.ToLower(strings.TrimSpace(p.Dir))
	if sortDir != "asc" && sortDir != "desc" {
		if sortBy == "rating" || sortBy == "release_date" {
			sortDir = "desc"
		} else {
			sortDir = "asc"
		}
	}

	catCounts := map[string]int{
		"all":    0,
		"game":   0,
		"update": 0,
		"dlc":    0,
		"demo":   0,
	}

	matched := make([]indexedTitle, 0, 128)
	for _, it := range c.items {
		if regionMask != 0 && (it.entry.Region&regionMask) == 0 {
			continue
		}
		if len(p.ExcludeTitleIDs) > 0 {
			if _, skip := p.ExcludeTitleIDs[it.dto.TitleID]; skip {
				continue
			}
		}
		if q != "" {
			if !strings.Contains(it.nameLower, q) && !strings.Contains(it.tidLower, qHex) {
				continue
			}
		}
		if vcFilter != "" {
			if strings.EqualFold(vcFilter, "wiiu") || strings.EqualFold(vcFilter, "native") || strings.EqualFold(vcFilter, "none") {
				if it.vcPlatform != "" {
					continue
				}
			} else if strings.EqualFold(vcFilter, "any") {
				if it.vcPlatform == "" {
					continue
				}
			} else if !strings.EqualFold(it.vcPlatform, vcFilter) {
				continue
			}
		}
		if mpFilter != "" && mpFilter != "all" {
			switch mpFilter {
			case "any", "true", "multiplayer":
				if !it.dto.Multiplayer {
					continue
				}
			case "local":
				if it.dto.LocalPlayers < 2 {
					continue
				}
			case "4p", "4+":
				if it.dto.LocalPlayers < 4 {
					continue
				}
			case "online":
				if it.dto.OnlinePlayers < 2 {
					continue
				}
			}
		}

		catCounts["all"]++
		catCounts[it.catKey]++

		if catFilter != "" && catFilter != "all" && it.catKey != catFilter {
			continue
		}
		matched = append(matched, it)
	}

	switch sortBy {
	case "rating":
		asc := sortDir == "asc"
		sort.Slice(matched, func(i, j int) bool {
			a, b := matched[i], matched[j]
			aHas, bHas := a.dto.Rating > 0, b.dto.Rating > 0
			if aHas != bHas {
				return aHas // rated always before unrated
			}
			if aHas && a.dto.Rating != b.dto.Rating {
				if asc {
					return a.dto.Rating < b.dto.Rating
				}
				return a.dto.Rating > b.dto.Rating
			}
			if aHas && a.dto.UserScore != b.dto.UserScore {
				if asc {
					return a.dto.UserScore < b.dto.UserScore
				}
				return a.dto.UserScore > b.dto.UserScore
			}
			if a.nameLower != b.nameLower {
				return a.nameLower < b.nameLower
			}
			return a.dto.TitleID < b.dto.TitleID
		})
	case "release_date":
		asc := sortDir == "asc"
		sort.Slice(matched, func(i, j int) bool {
			a, b := matched[i], matched[j]
			aHas, bHas := a.dto.ReleaseDate != "", b.dto.ReleaseDate != ""
			if aHas != bHas {
				return aHas // dated always before undated
			}
			if aHas && a.dto.ReleaseDate != b.dto.ReleaseDate {
				if asc {
					return a.dto.ReleaseDate < b.dto.ReleaseDate
				}
				return a.dto.ReleaseDate > b.dto.ReleaseDate
			}
			if a.nameLower != b.nameLower {
				return a.nameLower < b.nameLower
			}
			return a.dto.TitleID < b.dto.TitleID
		})
	default:
		if sortDir == "desc" {
			sort.Slice(matched, func(i, j int) bool {
				if matched[i].nameLower != matched[j].nameLower {
					return matched[i].nameLower > matched[j].nameLower
				}
				return matched[i].dto.TitleID > matched[j].dto.TitleID
			})
		}
	}

	total := len(matched)
	totalPages := (total + p.Limit - 1) / p.Limit
	if totalPages == 0 {
		totalPages = 1
	}
	if p.Page > totalPages {
		p.Page = totalPages
	}
	start := (p.Page - 1) * p.Limit
	if start > total {
		start = total
	}
	end := start + p.Limit
	if end > total {
		end = total
	}

	pageItems := make([]TitleDTO, 0, end-start)
	for _, it := range matched[start:end] {
		pageItems = append(pageItems, it.dto)
	}

	return SearchResult{
		Items:          pageItems,
		Total:          total,
		Page:           p.Page,
		Limit:          p.Limit,
		TotalPages:     totalPages,
		CategoryCounts: catCounts,
		VCPlatforms:    append([]string(nil), c.vcList...),
		UpdatedAt:      c.updatedAt.Format(time.RFC3339),
		Source:         c.source,
	}
}

// ParseTitleIDHex parses a 16-char hex string (allowing optional dashes or 0x prefix).
func ParseTitleIDHex(s string) (uint64, error) {
	clean := strings.TrimSpace(s)
	clean = strings.TrimPrefix(clean, "0x")
	clean = strings.TrimPrefix(clean, "0X")
	clean = strings.ReplaceAll(clean, "-", "")
	if len(clean) == 0 || len(clean) > 16 {
		return 0, fmt.Errorf("invalid title ID %q", s)
	}
	return strconv.ParseUint(clean, 16, 64)
}

func parseRegionFilter(r string) uint8 {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "usa", "us":
		return wiiudownloader.MCP_REGION_USA
	case "eur", "eu", "europe":
		return wiiudownloader.MCP_REGION_EUROPE
	case "jpn", "jp", "japan":
		return wiiudownloader.MCP_REGION_JAPAN
	default:
		return 0
	}
}

func categoryKey(cat uint8) string {
	switch cat {
	case wiiudownloader.TITLE_CATEGORY_GAME:
		return "game"
	case wiiudownloader.TITLE_CATEGORY_UPDATE:
		return "update"
	case wiiudownloader.TITLE_CATEGORY_DLC:
		return "dlc"
	case wiiudownloader.TITLE_CATEGORY_DEMO:
		return "demo"
	default:
		return "other"
	}
}
