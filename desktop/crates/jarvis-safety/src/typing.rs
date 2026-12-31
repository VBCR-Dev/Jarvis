//! Grapheme-cluster-safe UTF-16 input chunking.
//!
//! Ported from Freefall's `events.rs` (`clusters` and `type_chunks`): keeps
//! combining marks, ZWJ sequences, variation selectors, skin-tone modifiers,
//! and regional indicator flag pairs intact across `TYPE_CHUNK = 20` UTF-16
//! code-unit events.

use unicode_general_category::{GeneralCategory, get_general_category};

/// Maximum UTF-16 code units per unicode input event.
pub const TYPE_CHUNK: usize = 20;

const JOINER: char = '\u{200D}';

fn is_combining(c: char) -> bool {
    matches!(
        get_general_category(c),
        GeneralCategory::NonspacingMark
            | GeneralCategory::SpacingMark
            | GeneralCategory::EnclosingMark
    )
}

fn joins_previous(c: char) -> bool {
    c == JOINER
        || c == '\u{FE0E}'
        || c == '\u{FE0F}'
        || ('\u{1F3FB}'..='\u{1F3FF}').contains(&c)
        || is_combining(c)
}

fn is_regional(c: char) -> bool {
    ('\u{1F1E6}'..='\u{1F1FF}').contains(&c)
}

/// Groups scalar values into whole-glyph clusters.
///
/// Combining marks stay with their base character, emoji stay with their ZWJ,
/// skin-tone modifiers, or variation selectors, and pairs of regional
/// indicators stay together as one flag.
pub fn clusters(text: &[char]) -> Vec<&[char]> {
    let n = text.len();
    let mut out = Vec::new();
    let mut i = 0;
    while i < n {
        let mut j = i + 1;
        while j < n && (joins_previous(text[j]) || text[j - 1] == JOINER) {
            j += 1;
        }
        if j == i + 1 && is_regional(text[i]) && i + 1 < n && is_regional(text[i + 1]) {
            j = i + 2;
        }
        out.push(&text[i..j]);
        i = j;
    }
    out
}

/// Splits `text` into chunks of at most `limit` UTF-16 code units without
/// breaking grapheme clusters.
///
/// If a single cluster itself exceeds `limit` UTF-16 code units, it is split
/// on scalar boundaries at `limit`. A `limit` of 0 is treated as 1.
pub fn type_chunks(text: &str, limit: usize) -> Vec<String> {
    let limit = limit.max(1);
    let chars: Vec<char> = text.chars().collect();
    let mut out = Vec::new();
    let mut current = String::new();
    let mut used = 0;
    for cluster in clusters(&chars) {
        let size: usize = cluster.iter().map(|c| c.len_utf16()).sum();
        if size > limit {
            if !current.is_empty() {
                out.push(std::mem::take(&mut current));
                used = 0;
            }
            for &c in cluster {
                let units = c.len_utf16();
                if used + units > limit && !current.is_empty() {
                    out.push(std::mem::take(&mut current));
                    used = 0;
                }
                current.push(c);
                used += units;
            }
            continue;
        }
        if used + size > limit && !current.is_empty() {
            out.push(std::mem::take(&mut current));
            used = 0;
        }
        current.extend(cluster);
        used += size;
    }
    if !current.is_empty() {
        out.push(current);
    }
    out
}

/// Splits `text` into chunks using the default [`TYPE_CHUNK`] (20 UTF-16 units).
pub fn default_type_chunks(text: &str) -> Vec<String> {
    type_chunks(text, TYPE_CHUNK)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn ascii_splits_at_type_chunk_boundary() {
        let text = "abcdefghijklmnopqrstuvwxyz";
        let chunks = default_type_chunks(text);
        assert_eq!(chunks, vec!["abcdefghijklmnopqrst", "uvwxyz"]);
        assert!(
            chunks
                .iter()
                .all(|c| c.encode_utf16().count() <= TYPE_CHUNK)
        );
    }

    #[test]
    fn combining_marks_never_split_from_base() {
        // 19 ASCII 'a' + "e\u{0301}" (2 UTF-16 units) -> must push "e\u{0301}" to next chunk.
        let text = format!("{}e\u{0301}", "a".repeat(19));
        let chunks = default_type_chunks(&text);
        assert_eq!(chunks.len(), 2);
        assert_eq!(chunks[0], "a".repeat(19));
        assert_eq!(chunks[1], "e\u{0301}");
    }

    #[test]
    fn zwj_emoji_sequence_stays_intact() {
        // Family emoji: 4 astral code points + 3 ZWJ = 11 UTF-16 units.
        let family = "\u{1F468}\u{200D}\u{1F469}\u{200D}\u{1F467}\u{200D}\u{1F466}";
        let text = format!("{}{family}", "x".repeat(15));
        let chunks = default_type_chunks(&text);
        assert_eq!(chunks.len(), 2);
        assert_eq!(chunks[0], "x".repeat(15));
        assert_eq!(chunks[1], family);
    }

    #[test]
    fn variation_selector_and_skin_tone_stay_intact() {
        let heart = "\u{2764}\u{FE0F}"; // 2 UTF-16 units
        let wave = "\u{1F44B}\u{1F3FD}"; // 4 UTF-16 units
        let text = format!("{}{heart}{}{wave}", "a".repeat(19), "b".repeat(17));
        let chunks = default_type_chunks(&text);
        assert!(chunks.iter().any(|c| c.contains(heart)));
        assert!(chunks.iter().any(|c| c.contains(wave)));
        assert_eq!(chunks.concat(), text);
        assert!(
            chunks
                .iter()
                .all(|c| c.encode_utf16().count() <= TYPE_CHUNK)
        );
    }

    #[test]
    fn regional_indicator_flag_pair_never_splits() {
        let flag = "\u{1F1FA}\u{1F1F8}"; // 4 UTF-16 units
        let text = format!("{}{flag}", "a".repeat(18));
        let chunks = default_type_chunks(&text);
        assert_eq!(chunks.len(), 2);
        assert_eq!(chunks[0], "a".repeat(18));
        assert_eq!(chunks[1], flag);
    }

    #[test]
    fn oversized_single_cluster_splits_safely_at_limit() {
        let huge = format!("a{}", "\u{0301}".repeat(25));
        let chunks = default_type_chunks(&huge);
        assert_eq!(chunks.len(), 2);
        assert_eq!(chunks[0].encode_utf16().count(), TYPE_CHUNK);
        assert_eq!(chunks.concat(), huge);
    }
}
