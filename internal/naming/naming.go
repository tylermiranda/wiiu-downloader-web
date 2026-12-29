package naming

import (
	"fmt"
	"strings"
	"unicode"
)

// SanitizeFAT32Folder creates a collision-free, FAT32- and WUP-Installer-GX2-safe
// directory name for a Wii U title. Wii U's SD card filesystem is FAT32 and
// WUP Installer GX2 / FTPiiU choke on illegal FAT32 characters and certain
// non-ASCII trademark symbols (e.g. ™, ®).
func SanitizeFAT32Folder(name string, titleID uint64) string {
	suffix := fmt.Sprintf(" [%016X]", titleID)

	var b strings.Builder
	b.Grow(len(name))
	lastSpace := false

	for _, r := range name {
		switch r {
		case '™', '®', '©':
			continue
		case ':', '*', '?', '"', '<', '>', '|', '\\', '/', '\t', '\r', '\n':
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}

		// Keep clean printable ASCII so WUP Installer GX2 renders folder names reliably.
		if r < 0x20 || r > 0x7E {
			// Normalize common typographic punctuation to ASCII equivalents.
			switch r {
			case '’', '‘', '´', '`':
				b.WriteByte('\'')
				lastSpace = false
			case '“', '”':
				continue
			case '–', '—', '−':
				b.WriteByte('-')
				lastSpace = false
			case 'é', 'è', 'ê', 'ë':
				b.WriteByte('e')
				lastSpace = false
			case 'É', 'È', 'Ê', 'Ë':
				b.WriteByte('E')
				lastSpace = false
			case 'á', 'à', 'â', 'ä', 'ã', 'å':
				b.WriteByte('a')
				lastSpace = false
			case 'Á', 'À', 'Â', 'Ä', 'Ã', 'Å':
				b.WriteByte('A')
				lastSpace = false
			case 'í', 'ì', 'î', 'ï':
				b.WriteByte('i')
				lastSpace = false
			case 'ó', 'ò', 'ô', 'ö', 'õ':
				b.WriteByte('o')
				lastSpace = false
			case 'ú', 'ù', 'û', 'ü':
				b.WriteByte('u')
				lastSpace = false
			case 'ñ':
				b.WriteByte('n')
				lastSpace = false
			case 'ç':
				b.WriteByte('c')
				lastSpace = false
			default:
				if unicode.IsSpace(r) {
					if !lastSpace && b.Len() > 0 {
						b.WriteByte(' ')
						lastSpace = true
					}
				}
			}
			continue
		}

		if r == ' ' {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}

		b.WriteRune(r)
		lastSpace = false
	}

	cleaned := strings.TrimSpace(b.String())
	cleaned = strings.TrimRight(cleaned, ". ")
	cleaned = strings.TrimLeft(cleaned, ". ")

	// Keep folder names reasonably short for FAT32 + WUP Installer UI readability.
	const maxBaseLen = 72
	if len(cleaned) > maxBaseLen {
		cleaned = strings.TrimRight(cleaned[:maxBaseLen], ". -_")
	}
	if cleaned == "" {
		cleaned = "Title"
	}

	return cleaned + suffix
}

// FormatTitleID returns the canonical 16-char uppercase hex Wii U Title ID.
func FormatTitleID(titleID uint64) string {
	return fmt.Sprintf("%016X", titleID)
}
