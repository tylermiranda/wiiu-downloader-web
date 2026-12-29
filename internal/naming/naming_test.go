package naming

import (
	"strings"
	"testing"
)

func TestSanitizeFAT32Folder(t *testing.T) {
	tests := []struct {
		name    string
		titleID uint64
		want    string
	}{
		{
			name:    "The Legend of Zelda™: Breath of the Wild",
			titleID: 0x00050000101C9400,
			want:    "The Legend of Zelda Breath of the Wild [00050000101C9400]",
		},
		{
			name:    "Mario Kart™ 8 (USA)...",
			titleID: 0x000500001010EC00,
			want:    "Mario Kart 8 (USA) [000500001010EC00]",
		},
		{
			name:    "Pokémon® Rumble U: Café Edition",
			titleID: 0x0005000010123400,
			want:    "Pokemon Rumble U Cafe Edition [0005000010123400]",
		},
		{
			name:    "日本語タイトルのみ",
			titleID: 0x00050000101ABC00,
			want:    "Title [00050000101ABC00]",
		},
		{
			name:    "Bad/Chars\\Here:*?\"<>|Test",
			titleID: 0x0005000E1010EC00,
			want:    "Bad Chars Here Test [0005000E1010EC00]",
		},
	}

	for _, tc := range tests {
		got := SanitizeFAT32Folder(tc.name, tc.titleID)
		if got != tc.want {
			t.Errorf("SanitizeFAT32Folder(%q, %016X) = %q, want %q", tc.name, tc.titleID, got, tc.want)
		}
		if strings.ContainsAny(got, `:*?"<>|\/`) {
			t.Errorf("result %q contains illegal FAT32 chars", got)
		}
	}
}
