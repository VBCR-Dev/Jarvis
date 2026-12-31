#![forbid(unsafe_code)]

//! Grapheme-preserving UTF-16 chunker ported from Freefall's
//! `clients/brain/lines/src/events.rs` (`TYPE_CHUNK = 20`).

/// Maximum UTF-16 code units per typed input chunk.
pub const TYPE_CHUNK: usize = 20;

/// Groups `text` into extended grapheme clusters so combining marks, ZWJ
/// sequences, variation selectors, skin-tone modifiers, keycap sequences,
/// tag sequences, CRLF pairs, and regional indicator flag pairs are never split.
pub fn clusters(text: &str) -> Vec<&str> {
    if text.is_empty() {
        return Vec::new();
    }
    let mut out = Vec::new();
    let chars: Vec<(usize, char)> = text.char_indices().collect();
    let mut i = 0;
    while i < chars.len() {
        let start_byte = chars[i].0;
        let first = chars[i].1;
        i += 1;

        if first == '\r' && i < chars.len() && chars[i].1 == '\n' {
            i += 1;
            let end_byte = if i < chars.len() {
                chars[i].0
            } else {
                text.len()
            };
            out.push(&text[start_byte..end_byte]);
            continue;
        }

        if is_regional_indicator(first) && i < chars.len() && is_regional_indicator(chars[i].1) {
            i += 1;
            while i < chars.len() && is_cluster_extender(chars[i].1) {
                i += 1;
            }
            let end_byte = if i < chars.len() {
                chars[i].0
            } else {
                text.len()
            };
            out.push(&text[start_byte..end_byte]);
            continue;
        }

        loop {
            while i < chars.len() && is_cluster_extender(chars[i].1) {
                i += 1;
            }
            if i < chars.len() && chars[i].1 == '\u{200D}' {
                i += 1;
                if i < chars.len() {
                    i += 1;
                    continue;
                }
            }
            break;
        }

        let end_byte = if i < chars.len() {
            chars[i].0
        } else {
            text.len()
        };
        out.push(&text[start_byte..end_byte]);
    }
    out
}

/// Packs whole grapheme clusters into chunks of at most [`TYPE_CHUNK`] (20)
/// UTF-16 code units. A single grapheme cluster exceeding `TYPE_CHUNK` UTF-16
/// units is emitted intact as its own chunk rather than splitting the glyph.
pub fn type_chunks(text: &str) -> Vec<&str> {
    if text.is_empty() {
        return Vec::new();
    }
    let grapheme_list = clusters(text);
    let mut chunks = Vec::new();
    let mut chunk_start: Option<usize> = None;
    let mut chunk_end: usize = 0;
    let mut chunk_utf16: usize = 0;
    let base_ptr = text.as_ptr() as usize;

    for g in grapheme_list {
        let g_start = g.as_ptr() as usize - base_ptr;
        let g_end = g_start + g.len();
        let g_utf16: usize = g.chars().map(char::len_utf16).sum();

        match chunk_start {
            None => {
                chunk_start = Some(g_start);
                chunk_end = g_end;
                chunk_utf16 = g_utf16;
            }
            Some(start) => {
                if chunk_utf16 + g_utf16 <= TYPE_CHUNK {
                    chunk_end = g_end;
                    chunk_utf16 += g_utf16;
                } else {
                    chunks.push(&text[start..chunk_end]);
                    chunk_start = Some(g_start);
                    chunk_end = g_end;
                    chunk_utf16 = g_utf16;
                }
            }
        }
    }
    if let Some(start) = chunk_start {
        chunks.push(&text[start..chunk_end]);
    }
    chunks
}

fn is_regional_indicator(c: char) -> bool {
    matches!(c as u32, 0x1F1E6..=0x1F1FF)
}

fn is_cluster_extender(c: char) -> bool {
    let cp = c as u32;
    matches!(
        cp,
        0x0300..=0x036F
            | 0x0483..=0x0489
            | 0x0591..=0x05BD
            | 0x05BF
            | 0x05C1..=0x05C2
            | 0x05C4..=0x05C5
            | 0x05C7
            | 0x0610..=0x061A
            | 0x064B..=0x065F
            | 0x0670
            | 0x06D6..=0x06DC
            | 0x06DF..=0x06E4
            | 0x06E7..=0x06E8
            | 0x06EA..=0x06ED
            | 0x0900..=0x0903
            | 0x093A..=0x094F
            | 0x0951..=0x0957
            | 0x0962..=0x0963
            | 0x1AB0..=0x1AFF
            | 0x1DC0..=0x1DFF
            | 0x20D0..=0x20FF
            | 0xFE00..=0xFE0F
            | 0xFE20..=0xFE2F
            | 0x1F3FB..=0x1F3FF
            | 0xE0020..=0xE007F
            | 0xE0100..=0xE01EF
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn clusters_group_combining_zwj_vs_skin_tone_and_flags() {
        assert!(clusters("").is_empty());
        assert_eq!(clusters("e\u{0301}x"), vec!["e\u{0301}", "x"]);
        assert_eq!(clusters("🇺🇸🇬🇧🇯🇵"), vec!["🇺🇸", "🇬🇧", "🇯🇵"]);
        assert_eq!(clusters("👨‍👩‍👧‍👦!"), vec!["👨‍👩‍👧‍👦", "!"]);
        assert_eq!(clusters("👩‍💻👍🏽"), vec!["👩‍💻", "👍🏽"]);
        assert_eq!(clusters("🏳️‍🌈a"), vec!["🏳️‍🌈", "a"]);
        assert_eq!(
            clusters("1\u{FE0F}\u{20E3}b"),
            vec!["1\u{FE0F}\u{20E3}", "b"]
        );
        assert_eq!(clusters("a\r\nb"), vec!["a", "\r\n", "b"]);
    }

    #[test]
    fn type_chunks_respects_type_chunk_20_utf16_without_splitting_glyphs() {
        assert!(type_chunks("").is_empty());

        // 25 ASCII chars -> 20 + 5
        let ascii = "a".repeat(25);
        assert_eq!(
            type_chunks(&ascii),
            vec!["a".repeat(20).as_str(), "a".repeat(5).as_str()]
        );

        // 19 ASCII + 1 flag (4 UTF-16 units) -> 19 + flag
        let boundary = format!("{}🇺🇸", "a".repeat(19));
        let chunks = type_chunks(&boundary);
        assert_eq!(chunks, vec!["a".repeat(19).as_str(), "🇺🇸"]);
        assert_eq!(chunks.concat(), boundary);

        // 18 ASCII + combining é (2 UTF-16 units) -> fits in 1 chunk of 20
        let exact = format!("{}e\u{0301}", "a".repeat(18));
        assert_eq!(type_chunks(&exact), vec![exact.as_str()]);

        // 15 ASCII + family emoji (11 UTF-16 units) -> splits before family emoji
        let family = format!("{}👨‍👩‍👧‍👦", "a".repeat(15));
        let chunks = type_chunks(&family);
        assert_eq!(chunks, vec!["a".repeat(15).as_str(), "👨‍👩‍👧‍👦"]);

        // Single oversized grapheme (>20 UTF-16 units) stays intact
        let huge_zwj = "👨\u{200D}👩\u{200D}👧\u{200D}👦\u{200D}👨\u{200D}👩\u{200D}👧\u{200D}👦";
        let chunks = type_chunks(huge_zwj);
        assert_eq!(chunks, vec![huge_zwj]);
    }
}
