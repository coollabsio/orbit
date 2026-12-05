package mimeparse

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

type decoderFunc func([]byte) string

func singleByte(table *[256]rune) decoderFunc {
	return func(bytes []byte) string {
		var out strings.Builder
		out.Grow(len(bytes) * 2)
		for _, b := range bytes {
			out.WriteRune(table[b])
		}
		return out.String()
	}
}

var (
	decISO88592  = singleByte(&tableISO88592)
	decISO88593  = singleByte(&tableISO88593)
	decISO88594  = singleByte(&tableISO88594)
	decISO88595  = singleByte(&tableISO88595)
	decISO88596  = singleByte(&tableISO88596)
	decISO88597  = singleByte(&tableISO88597)
	decISO88598  = singleByte(&tableISO88598)
	decISO88599  = singleByte(&tableISO88599)
	decISO885910 = singleByte(&tableISO885910)
	decISO885913 = singleByte(&tableISO885913)
	decISO885914 = singleByte(&tableISO885914)
	decISO885915 = singleByte(&tableISO885915)
	decISO885916 = singleByte(&tableISO885916)
	decIBM850    = singleByte(&tableIBM850)
	decKOI8R     = singleByte(&tableKOI8R)
	decKOI8U     = singleByte(&tableKOI8U)
	decTIS620    = singleByte(&tableTIS620)
	decCP1250    = singleByte(&tableCP1250)
	decCP1251    = singleByte(&tableCP1251)
	decCP1252    = singleByte(&tableCP1252)
	decCP1253    = singleByte(&tableCP1253)
	decCP1254    = singleByte(&tableCP1254)
	decCP1255    = singleByte(&tableCP1255)
	decCP1256    = singleByte(&tableCP1256)
	decCP1257    = singleByte(&tableCP1257)
	decCP1258    = singleByte(&tableCP1258)
	decMacintosh = singleByte(&tableMACINTOSH)

	decShiftJIS     = bomSniffing(whatwgShiftJIS)
	decBig5         = bomSniffing(whatwgBig5)
	decEUCJP        = bomSniffing(whatwgEUCJP)
	decEUCKR        = bomSniffing(whatwgEUCKR)
	decGB18030      = bomSniffing(whatwgGB18030)
	decGBK          = bomSniffing(whatwgGB18030) // the WHATWG gbk decoder is the gb18030 decoder
	decISO2022JP    = bomSniffing(whatwgISO2022JP)
	decWindows874   = bomSniffing(whatwgSingleByte(charmap.Windows874))
	decIBM866       = bomSniffing(whatwgSingleByte(charmap.CodePage866))
	decXMacCyrillic = bomSniffing(whatwgSingleByte(charmap.MacintoshCyrillic))
	decXUserDefined = bomSniffing(whatwgXUserDefined)
	decReplacement  = bomSniffing(whatwgReplacement)
)

// charsets maps charset names to decoders (names lowercased, '-' as '_').
var charsets = map[string]decoderFunc{
	"850": decIBM850, "866": decIBM866, "ansi_x3.4_1968": decCP1252, "arabic": decISO88596, "ascii": decCP1252,
	"asmo_708": decISO88596, "big5": decBig5, "big5_hkscs": decBig5, "chinese": decGBK, "cn_big5": decBig5,
	"cp1250": decCP1250, "cp1251": decCP1251, "cp1252": decCP1252, "cp1253": decCP1253, "cp1254": decCP1254,
	"cp1255": decCP1255, "cp1256": decCP1256, "cp1257": decCP1257, "cp1258": decCP1258, "cp819": decCP1252,
	"cp850": decIBM850, "cp866": decIBM866, "cp936": decGBK, "csbig5": decBig5, "cseuckr": decEUCKR,
	"cseucpkdfmtjapanese": decEUCJP, "csgb18030": decGB18030, "csgb2312": decGBK, "csgbk": decGBK,
	"csibm866": decIBM866, "csiso2022jp": decISO2022JP, "csiso2022kr": decReplacement,
	"csiso58gb231280": decGBK, "csiso885913": decISO885913, "csiso885914": decISO885914,
	"csiso885915": decISO885915, "csiso885916": decISO885916, "csiso88596e": decISO88596,
	"csiso88596i": decISO88596, "csiso88598e": decISO88598, "csiso88598i": decISO88598,
	"csisolatin1": decCP1252, "csisolatin2": decISO88592, "csisolatin3": decISO88593, "csisolatin4": decISO88594,
	"csisolatin5": decISO88599, "csisolatin6": decISO885910, "csisolatin9": decISO885915,
	"csisolatinarabic": decISO88596, "csisolatincyrillic": decISO88595, "csisolatingreek": decISO88597,
	"csisolatinhebrew": decISO88598, "cskoi8r": decKOI8R, "cskoi8u": decKOI8U, "csksc56011987": decEUCKR,
	"csmacintosh": decMacintosh, "cspc850multilingual": decIBM850, "csshiftjis": decShiftJIS,
	"cstis620": decTIS620, "csunicode": decodeUTF16, "csutf16": decodeUTF16, "csutf16be": decodeUTF16BE,
	"csutf16le": decodeUTF16LE, "csutf7": decodeUTF7, "cswindows1250": decCP1250, "cswindows1251": decCP1251,
	"cswindows1252": decCP1252, "cswindows1253": decCP1253, "cswindows1254": decCP1254,
	"cswindows1255": decCP1255, "cswindows1256": decCP1256, "cswindows1257": decCP1257,
	"cswindows1258": decCP1258, "cswindows874": decWindows874, "cyrillic": decISO88595, "dos_874": decWindows874,
	"ecma_114": decISO88596, "ecma_118": decISO88597, "elot_928": decISO88597, "euc_jp": decEUCJP,
	"euc_kr": decEUCKR, "extended_unix_code_packed_format_for_japanese": decEUCJP, "gb18030": decGB18030,
	"gb2312": decGB18030, "gb_2312": decGBK, "gb_2312_80": decGBK, "gbk": decGBK, "greek": decISO88597,
	"greek8": decISO88597, "hebrew": decISO88598, "hz_gb_2312": decReplacement, "ibm819": decCP1252,
	"ibm850": decIBM850, "ibm866": decIBM866, "iso88591": decCP1252, "iso885910": decISO885910,
	"iso885911": decTIS620, "iso885913": decISO885913, "iso885914": decISO885914, "iso885915": decISO885915,
	"iso88592": decISO88592, "iso88593": decISO88593, "iso88594": decISO88594, "iso88595": decISO88595,
	"iso88596": decISO88596, "iso88597": decISO88597, "iso88598": decISO88598, "iso88599": decISO88599,
	"iso8859_1": decCP1252, "iso8859_10": decISO885910, "iso8859_11": decTIS620, "iso8859_13": decISO885913,
	"iso8859_14": decISO885914, "iso8859_15": decISO885915, "iso8859_2": decISO88592, "iso8859_3": decISO88593,
	"iso8859_4": decISO88594, "iso8859_5": decISO88595, "iso8859_6": decISO88596, "iso8859_7": decISO88597,
	"iso8859_8": decISO88598, "iso8859_9": decISO88599, "iso_10646_ucs_2": decodeUTF16,
	"iso_2022_cn": decReplacement, "iso_2022_cn_ext": decReplacement, "iso_2022_jp": decISO2022JP,
	"iso_2022_kr": decReplacement, "iso_8859_1": decCP1252, "iso_8859_10": decISO885910,
	"iso_8859_10:1992": decISO885910, "iso_8859_11": decTIS620, "iso_8859_13": decISO885913,
	"iso_8859_14": decISO885914, "iso_8859_14:1998": decISO885914, "iso_8859_15": decISO885915,
	"iso_8859_16": decISO885916, "iso_8859_16:2001": decISO885916, "iso_8859_1:1987": decCP1252,
	"iso_8859_2": decISO88592, "iso_8859_2:1987": decISO88592, "iso_8859_3": decISO88593,
	"iso_8859_3:1988": decISO88593, "iso_8859_4": decISO88594, "iso_8859_4:1988": decISO88594,
	"iso_8859_5": decISO88595, "iso_8859_5:1988": decISO88595, "iso_8859_6": decISO88596,
	"iso_8859_6:1987": decISO88596, "iso_8859_6_e": decISO88596, "iso_8859_6_i": decISO88596,
	"iso_8859_7": decISO88597, "iso_8859_7:1987": decISO88597, "iso_8859_8": decISO88598,
	"iso_8859_8:1988": decISO88598, "iso_8859_8_e": decISO88598, "iso_8859_8_i": decISO88598,
	"iso_8859_9": decISO88599, "iso_8859_9:1989": decISO88599, "iso_celtic": decISO885914,
	"iso_ir_100": decCP1252, "iso_ir_101": decISO88592, "iso_ir_109": decISO88593, "iso_ir_110": decISO88594,
	"iso_ir_126": decISO88597, "iso_ir_127": decISO88596, "iso_ir_138": decISO88598, "iso_ir_144": decISO88595,
	"iso_ir_148": decISO88599, "iso_ir_149": decEUCKR, "iso_ir_157": decISO885910, "iso_ir_199": decISO885914,
	"iso_ir_226": decISO885916, "iso_ir_58": decGBK, "koi": decKOI8R, "koi8": decKOI8R, "koi8_r": decKOI8R,
	"koi8_ru": decKOI8U, "koi8_u": decKOI8U, "korean": decEUCKR, "ks_c_5601_1987": decEUCKR,
	"ks_c_5601_1989": decEUCKR, "ksc5601": decEUCKR, "ksc_5601": decEUCKR, "l1": decCP1252,
	"l10": decISO885916, "l2": decISO88592, "l3": decISO88593, "l4": decISO88594, "l5": decISO88599,
	"l6": decISO885910, "l8": decISO885914, "l9": decISO885915, "latin1": decCP1252, "latin10": decISO885916,
	"latin2": decISO88592, "latin3": decISO88593, "latin4": decISO88594, "latin5": decISO88599,
	"latin6": decISO885910, "latin8": decISO885914, "latin_9": decISO885915, "logical": decISO88598,
	"mac": decMacintosh, "macintosh": decMacintosh, "ms932": decShiftJIS, "ms936": decGBK,
	"ms_kanji": decShiftJIS, "replacement": decReplacement, "shift_jis": decShiftJIS, "sjis": decShiftJIS,
	"sun_eu_greek": decISO88597, "tis_620": decTIS620, "ucs_2": decodeUTF16, "unicode": decodeUTF16,
	"unicodefeff": decodeUTF16, "unicodefffe": decodeUTF16BE, "us_ascii": decCP1252, "utf_16": decodeUTF16,
	"utf_16be": decodeUTF16BE, "utf_16le": decodeUTF16LE, "utf_7": decodeUTF7, "visual": decISO88598,
	"windows_1250": decCP1250, "windows_1251": decCP1251, "windows_1252": decCP1252, "windows_1253": decCP1253,
	"windows_1254": decCP1254, "windows_1255": decCP1255, "windows_1256": decCP1256, "windows_1257": decCP1257,
	"windows_1258": decCP1258, "windows_31j": decShiftJIS, "windows_874": decWindows874, "windows_936": decGBK,
	"windows_949": decEUCKR, "x_cp1250": decCP1250, "x_cp1251": decCP1251, "x_cp1252": decCP1252,
	"x_cp1253": decCP1253, "x_cp1254": decCP1254, "x_cp1255": decCP1255, "x_cp1256": decCP1256,
	"x_cp1257": decCP1257, "x_cp1258": decCP1258, "x_euc_jp": decEUCJP, "x_gbk": decGBK,
	"x_mac_cyrillic": decXMacCyrillic, "x_mac_roman": decMacintosh, "x_mac_ukrainian": decXMacCyrillic,
	"x_sjis": decShiftJIS, "x_user_defined": decXUserDefined, "x_x_big5": decBig5,
}

// charsetDecoder is charset_decoder: the name is lowercased with '-' as '_' and cut to 45 bytes; nil for
// UTF-8 and unknown names (the caller then decodes UTF-8 lossily).
func charsetDecoder(charset []byte) decoderFunc {
	var key [45]byte
	for i := 0; i < len(charset) && i < len(key); i++ {
		ch := charset[i]
		switch {
		case ch >= 'A' && ch <= 'Z':
			ch += 32
		case ch == '-':
			ch = '_'
		}
		key[i] = ch
	}
	n := min(max(len(charset), 1), len(key))
	return charsets[string(key[:n])]
}

// decodeUTF7 decodes UTF-7.
func decodeUTF7(bytes []byte) string {
	var out strings.Builder
	var units []uint16
	var pending byte
	hasPending := false
	var b64 uint32
	var byteCount uint8
	inB64 := false
	addUnits := func(n int) {
		for i := 0; i < n; i++ {
			b := byte(b64 >> (8 * i))
			if hasPending {
				units = append(units, uint16(pending)<<8|uint16(b))
				hasPending = false
			} else {
				pending, hasPending = b, true
			}
		}
	}
	for _, ch := range bytes {
		switch {
		case inB64:
			val := base64Map[byteCount][ch]
			if val < b64Invalid {
				byteCount = (byteCount + 1) & 3
				if byteCount == 1 {
					b64 = val
				} else {
					b64 |= val
					if byteCount == 0 {
						addUnits(3)
					}
				}
				continue
			}
			switch byteCount {
			case 1, 2:
				addUnits(1)
			case 3:
				addUnits(2)
			}
			if len(units) > 0 {
				out.WriteString(decodeUTF16Units(units))
				units = units[:0]
			} else if byteCount > 0 || hasPending {
				out.WriteRune(utf8.RuneError)
			} else {
				out.WriteByte('+')
				out.WriteRune(rune(ch))
			}
			hasPending = false
			byteCount = 0
			inB64 = false
		case ch == '+':
			inB64 = true
		default:
			out.WriteRune(rune(ch))
		}
	}
	return out.String()
}

// decodeUTF16Units is char::decode_utf16 with unpaired surrogates as U+FFFD.
func decodeUTF16Units(units []uint16) string {
	var out strings.Builder
	for i := 0; i < len(units); i++ {
		unit := units[i]
		switch {
		case unit < 0xD800 || unit > 0xDFFF:
			out.WriteRune(rune(unit))
		case unit <= 0xDBFF && i+1 < len(units) && units[i+1] >= 0xDC00 && units[i+1] <= 0xDFFF:
			out.WriteRune(0x10000 + (rune(unit)-0xD800)<<10 + rune(units[i+1]) - 0xDC00)
			i++
		default:
			out.WriteRune(utf8.RuneError)
		}
	}
	return out.String()
}

func decodeUTF16With(bytes []byte, bigEndian bool) string {
	if len(bytes) < 2 {
		return ""
	}
	units := make([]uint16, len(bytes)/2)
	for i := range units {
		a, b := bytes[2*i], bytes[2*i+1]
		if bigEndian {
			units[i] = uint16(a)<<8 | uint16(b)
		} else {
			units[i] = uint16(b)<<8 | uint16(a)
		}
	}
	return decodeUTF16Units(units)
}

func decodeUTF16LE(bytes []byte) string { return decodeUTF16With(bytes, false) }

func decodeUTF16BE(bytes []byte) string { return decodeUTF16With(bytes, true) }

// decodeUTF16 reads a byte order mark and defaults to little endian.
func decodeUTF16(bytes []byte) string {
	if len(bytes) >= 2 {
		switch {
		case bytes[0] == 0xFE && bytes[1] == 0xFF:
			return decodeUTF16With(bytes[2:], true)
		case bytes[0] == 0xFF && bytes[1] == 0xFE:
			return decodeUTF16With(bytes[2:], false)
		}
	}
	return decodeUTF16With(bytes, false)
}
