package tui

import "unicode/utf8"

// 中文輸入法開著時，指令鍵可能以全形字元（ｚ）或注音符號（ㄈ）送進來。這個程式沒有任何文字輸入，
// 所以單一字元一律換回對應的英文按鍵；組字中的輸入法不會把按鍵送出，那部分只能請使用者切回英文。

// zhuyinKeys 是大千（標準）注音鍵盤：注音符號 → 同一個實體鍵上的小寫英文或數字鍵
var zhuyinKeys = map[rune]rune{
	'ㄅ': '1', 'ㄉ': '2', 'ˇ': '3', 'ˋ': '4', 'ㄓ': '5', 'ˊ': '6', '˙': '7', 'ㄚ': '8', 'ㄞ': '9', 'ㄢ': '0', 'ㄦ': '-',
	'ㄆ': 'q', 'ㄊ': 'w', 'ㄍ': 'e', 'ㄐ': 'r', 'ㄔ': 't', 'ㄗ': 'y', 'ㄧ': 'u', 'ㄛ': 'i', 'ㄟ': 'o', 'ㄣ': 'p',
	'ㄇ': 'a', 'ㄋ': 's', 'ㄎ': 'd', 'ㄑ': 'f', 'ㄕ': 'g', 'ㄘ': 'h', 'ㄨ': 'j', 'ㄜ': 'k', 'ㄠ': 'l', 'ㄤ': ';',
	'ㄈ': 'z', 'ㄌ': 'x', 'ㄏ': 'c', 'ㄒ': 'v', 'ㄖ': 'b', 'ㄙ': 'n', 'ㄩ': 'm', 'ㄝ': ',', 'ㄡ': '.', 'ㄥ': '/',
}

// normalizeKey 把輸入法送來的單一字元換回英文按鍵：全形英數與符號（U+FF01–U+FF5E）轉半形、
// 全形空白轉空白、注音符號依大千配置轉回同一個鍵。其他按鍵原樣回傳。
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
