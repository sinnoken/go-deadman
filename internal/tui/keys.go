package tui

import "unicode/utf8"

// With a Chinese IME on, command keys may arrive as full-width characters (ｚ) or Zhuyin symbols (ㄈ). This program has no text input,
// so every single character is mapped back to its English key; an IME that is still composing sends nothing, and the user must switch back to English.

// zhuyinKeys is the Dachen (standard) Zhuyin layout: each symbol maps to the lowercase letter or digit on the same physical key.
// Other layouts (Eten, Hsu, ...) place symbols differently, so keys that would damage state are deliberately unmapped: q (quit), r (reset stats),
// p and d (change packet settings, which reset stats). Users of other layouts at worst get no response or a harmless key,
// never an accidental quit or data wipe. Stats-clearing keys are listed in destructiveKeys (confirm.go);
// TestZhuyinNeverMapsToDestructiveKeys checks that this table never maps to them.
var zhuyinKeys = map[rune]rune{
	'ㄅ': '1', 'ㄉ': '2', 'ˇ': '3', 'ˋ': '4', 'ㄓ': '5', 'ˊ': '6', '˙': '7', 'ㄚ': '8', 'ㄞ': '9', 'ㄢ': '0', 'ㄦ': '-',
	'ㄊ': 'w', 'ㄍ': 'e', 'ㄔ': 't', 'ㄗ': 'y', 'ㄧ': 'u', 'ㄛ': 'i', 'ㄟ': 'o',
	'ㄇ': 'a', 'ㄋ': 's', 'ㄑ': 'f', 'ㄕ': 'g', 'ㄘ': 'h', 'ㄨ': 'j', 'ㄜ': 'k', 'ㄠ': 'l', 'ㄤ': ';',
	'ㄈ': 'z', 'ㄌ': 'x', 'ㄏ': 'c', 'ㄒ': 'v', 'ㄖ': 'b', 'ㄙ': 'n', 'ㄩ': 'm', 'ㄝ': ',', 'ㄡ': '.', 'ㄥ': '/',
}

// normalizeKey maps a single IME character back to an English key: full-width alphanumerics and symbols (U+FF01-U+FF5E) to half-width,
// full-width space to space, Zhuyin symbols to the same key per the Dachen layout. Other keys are returned unchanged.
func normalizeKey(key string) string {
	r, size := utf8.DecodeRuneInString(key)
	if size == 0 || size != len(key) {
		return key
	}
	switch {
	case r >= 0xFF01 && r <= 0xFF5E:
		return string(r - 0xFEE0)
	case r == 0x3000:
		return " "
	}
	if k, ok := zhuyinKeys[r]; ok {
		return string(k)
	}
	return key
}
