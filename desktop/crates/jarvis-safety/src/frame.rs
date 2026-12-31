//! Non-panicking pixel buffer helpers for frame readback, cropping, and masking.
//!
//! Ported from Freefall's `frame.rs`: short texture readbacks, invalid row
//! pitches, integer overflows, and out-of-bounds crop rectangles return typed
//! [`FrameError`] values instead of panicking.

use std::fmt;

/// Maximum longer edge before encoding.
pub const MAX_EDGE: u32 = 1920;

/// Typed errors returned by frame operations instead of panicking.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum FrameError {
    /// Staging texture readback buffer was shorter than required for `width * height`.
    ShortReadback { expected: usize, actual: usize },
    /// Row pitch was smaller than `width * 4` bytes.
    InvalidRowPitch { row_bytes: usize, row_pitch: usize },
    /// Crop region did not intersect the source frame.
    RegionOutsideDisplay,
    /// Dimensions or channel count are invalid or zero.
    InvalidDimensions(&'static str),
    /// Frame buffer length does not match `width * height * channels`.
    BufferSizeMismatch { expected: usize, actual: usize },
    /// Size calculation overflowed `usize`.
    IntegerOverflow,
}

impl fmt::Display for FrameError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            FrameError::ShortReadback { expected, actual } => {
                write!(
                    f,
                    "capture: short texture readback (need at least {expected} bytes, got {actual})"
                )
            }
            FrameError::InvalidRowPitch {
                row_bytes,
                row_pitch,
            } => write!(
                f,
                "capture: invalid row pitch {row_pitch} (row requires {row_bytes} bytes)"
            ),
            FrameError::RegionOutsideDisplay => write!(f, "capture: region outside the display"),
            FrameError::InvalidDimensions(msg) => write!(f, "capture: invalid dimensions: {msg}"),
            FrameError::BufferSizeMismatch { expected, actual } => write!(
                f,
                "capture: buffer size mismatch (expected {expected} bytes, got {actual})"
            ),
            FrameError::IntegerOverflow => write!(f, "capture: frame size overflow"),
        }
    }
}

impl std::error::Error for FrameError {}

/// Packed 8-bit BGRA image, `width * 4` bytes per row.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Bgra {
    pub width: u32,
    pub height: u32,
    pub data: Vec<u8>,
}

/// Whether a captured frame's content size has pixels to read.
pub fn has_pixels(width: i32, height: i32) -> bool {
    width > 0 && height > 0
}

/// Whether a captured frame's content grew larger than its staging buffers.
pub fn cut_off(content: [i32; 2], buffers: [i32; 2]) -> bool {
    content[0] > buffers[0] || content[1] > buffers[1]
}

impl Bgra {
    /// Creates an opaque black BGRA frame (`[0, 0, 0, 255]` per pixel).
    pub fn black(width: u32, height: u32) -> Result<Bgra, FrameError> {
        let len = (width as usize)
            .checked_mul(height as usize)
            .and_then(|n| n.checked_mul(4))
            .ok_or(FrameError::IntegerOverflow)?;
        let mut data = vec![0u8; len];
        for px in data.as_chunks_mut::<4>().0 {
            px[3] = 255;
        }
        Ok(Bgra {
            width,
            height,
            data,
        })
    }

    /// Reads packed BGRA rows from a padded staging texture (`row_pitch` bytes apart).
    ///
    /// Returns [`FrameError::InvalidRowPitch`] or [`FrameError::ShortReadback`]
    /// instead of panicking on malformed readbacks.
    pub fn from_rows(
        width: u32,
        height: u32,
        row_pitch: usize,
        src: &[u8],
    ) -> Result<Bgra, FrameError> {
        let row = (width as usize)
            .checked_mul(4)
            .ok_or(FrameError::IntegerOverflow)?;
        if row_pitch < row {
            return Err(FrameError::InvalidRowPitch {
                row_bytes: row,
                row_pitch,
            });
        }
        let h = height as usize;
        if h == 0 || width == 0 {
            return Ok(Bgra {
                width,
                height,
                data: Vec::new(),
            });
        }
        let needed = row_pitch
            .checked_mul(h - 1)
            .and_then(|n| n.checked_add(row))
            .ok_or(FrameError::IntegerOverflow)?;
        if src.len() < needed {
            return Err(FrameError::ShortReadback {
                expected: needed,
                actual: src.len(),
            });
        }
        let total = row.checked_mul(h).ok_or(FrameError::IntegerOverflow)?;
        let mut data = Vec::with_capacity(total);
        for y in 0..h {
            let start = y * row_pitch;
            data.extend_from_slice(&src[start..start + row]);
        }
        Ok(Bgra {
            width,
            height,
            data,
        })
    }

    fn px(&self, x: u32, y: u32) -> [u8; 4] {
        let i = (y as usize * self.width as usize + x as usize) * 4;
        self.data
            .get(i..i + 4)
            .map(|s| [s[0], s[1], s[2], s[3]])
            .unwrap_or([0, 0, 0, 255])
    }
}

fn clamp_rect(r: [f64; 4], w: u32, h: u32) -> Option<[u32; 4]> {
    if !r.iter().all(|v| v.is_finite()) || r[2] <= 0.0 || r[3] <= 0.0 {
        return None;
    }
    let x0 = r[0].floor().max(0.0) as i64;
    let y0 = r[1].floor().max(0.0) as i64;
    let x1 = ((r[0] + r[2]).ceil() as i64).min(w as i64);
    let y1 = ((r[1] + r[3]).ceil() as i64).min(h as i64);
    (x1 > x0 && y1 > y0).then_some([x0 as u32, y0 as u32, (x1 - x0) as u32, (y1 - y0) as u32])
}

/// Crops `src` (whose top-left pixel is at global `origin`) to `region` (global pixels).
///
/// Returns [`FrameError::RegionOutsideDisplay`] when the crop rectangle does not
/// intersect `src`, or [`FrameError::BufferSizeMismatch`] if `src.data` is truncated.
pub fn crop(src: &Bgra, origin: [f64; 2], region: [f64; 4]) -> Result<Bgra, FrameError> {
    if !origin.iter().all(|v| v.is_finite()) {
        return Err(FrameError::RegionOutsideDisplay);
    }
    let expected = (src.width as usize)
        .checked_mul(src.height as usize)
        .and_then(|n| n.checked_mul(4))
        .ok_or(FrameError::IntegerOverflow)?;
    if src.data.len() < expected {
        return Err(FrameError::BufferSizeMismatch {
            expected,
            actual: src.data.len(),
        });
    }
    let local = [
        region[0] - origin[0],
        region[1] - origin[1],
        region[2],
        region[3],
    ];
    let [x, y, w, h] =
        clamp_rect(local, src.width, src.height).ok_or(FrameError::RegionOutsideDisplay)?;
    let out_len = (w as usize)
        .checked_mul(h as usize)
        .and_then(|n| n.checked_mul(4))
        .ok_or(FrameError::IntegerOverflow)?;
    let mut data = Vec::with_capacity(out_len);
    for row in y..y + h {
        let start = (row as usize * src.width as usize + x as usize) * 4;
        let end = start + w as usize * 4;
        let slice = src
            .data
            .get(start..end)
            .ok_or(FrameError::BufferSizeMismatch {
                expected,
                actual: src.data.len(),
            })?;
        data.extend_from_slice(slice);
    }
    Ok(Bgra {
        width: w,
        height: h,
        data,
    })
}

/// Scales down until neither edge exceeds `max_edge` (box filter, aspect preserved).
pub fn fit(src: Bgra, max_edge: u32) -> Bgra {
    let edge = max_edge.max(1);
    if src.height <= src.width.max(edge) || src.width == 0 {
        return downscale(src, edge);
    }
    let width = ((src.width as u64 * edge as u64) / src.height as u64).max(1) as u32;
    resize(&src, width, edge)
}

/// Scales down to at most `max_width` wide (box filter), preserving aspect ratio.
pub fn downscale(src: Bgra, max_width: u32) -> Bgra {
    let max_width = max_width.max(1);
    if src.width <= max_width || src.height == 0 {
        return src;
    }
    let w = max_width;
    let h = ((src.height as u64 * w as u64) / src.width as u64).max(1) as u32;
    resize(&src, w, h)
}

fn resize(src: &Bgra, w: u32, h: u32) -> Bgra {
    let mut data = vec![0u8; w as usize * h as usize * 4];
    for y in 0..h {
        let y0 = y as u64 * src.height as u64 / h as u64;
        let y1 = ((y as u64 + 1) * src.height as u64 / h as u64).max(y0 + 1);
        for x in 0..w {
            let x0 = x as u64 * src.width as u64 / w as u64;
            let x1 = ((x as u64 + 1) * src.width as u64 / w as u64).max(x0 + 1);
            let mut acc = [0u64; 4];
            for sy in y0..y1 {
                for sx in x0..x1 {
                    let p = src.px(sx as u32, sy as u32);
                    for c in 0..4 {
                        acc[c] += p[c] as u64;
                    }
                }
            }
            let n = (y1 - y0) * (x1 - x0);
            let i = (y as usize * w as usize + x as usize) * 4;
            for c in 0..4 {
                data[i + c] = (acc[c] / n) as u8;
            }
        }
    }
    Bgra {
        width: w,
        height: h,
        data,
    }
}

/// Converts packed BGRA to 4-byte-padded 24-bit BGR rows.
pub fn to_bgr24(src: &Bgra) -> Result<(u32, Vec<u8>), FrameError> {
    let expected = (src.width as usize)
        .checked_mul(src.height as usize)
        .and_then(|n| n.checked_mul(4))
        .ok_or(FrameError::IntegerOverflow)?;
    if src.data.len() < expected {
        return Err(FrameError::BufferSizeMismatch {
            expected,
            actual: src.data.len(),
        });
    }
    let stride = (src.width as usize)
        .checked_mul(3)
        .map(|n| n.div_ceil(4) * 4)
        .ok_or(FrameError::IntegerOverflow)?;
    let out_len = stride
        .checked_mul(src.height as usize)
        .ok_or(FrameError::IntegerOverflow)?;
    let mut out = vec![0u8; out_len];
    for y in 0..src.height as usize {
        for x in 0..src.width as usize {
            let s = (y * src.width as usize + x) * 4;
            let d = y * stride + x * 3;
            out[d..d + 3].copy_from_slice(&src.data[s..s + 3]);
        }
    }
    Ok((stride as u32, out))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn from_rows_rejects_short_readback_without_panicking() {
        let short = vec![0u8; 10];
        let err = Bgra::from_rows(4, 2, 16, &short).unwrap_err();
        assert_eq!(
            err,
            FrameError::ShortReadback {
                expected: 32,
                actual: 10
            }
        );
    }

    #[test]
    fn from_rows_rejects_invalid_row_pitch() {
        let buf = vec![0u8; 64];
        let err = Bgra::from_rows(4, 2, 12, &buf).unwrap_err();
        assert_eq!(
            err,
            FrameError::InvalidRowPitch {
                row_bytes: 16,
                row_pitch: 12
            }
        );
    }

    #[test]
    fn from_rows_unpacks_padded_stride() {
        // 2x2 image, row_pitch = 12 (8 pixel bytes + 4 padding bytes)
        let mut src = vec![0u8; 24];
        src[0..8].copy_from_slice(&[1, 2, 3, 255, 4, 5, 6, 255]);
        src[12..20].copy_from_slice(&[7, 8, 9, 255, 10, 11, 12, 255]);
        let img = Bgra::from_rows(2, 2, 12, &src).unwrap();
        assert_eq!(img.width, 2);
        assert_eq!(img.height, 2);
        assert_eq!(
            img.data,
            vec![1, 2, 3, 255, 4, 5, 6, 255, 7, 8, 9, 255, 10, 11, 12, 255]
        );
    }

    #[test]
    fn crop_rejects_out_of_bounds_region_without_panicking() {
        let img = Bgra::black(10, 10).unwrap();
        let err = crop(&img, [0.0, 0.0], [20.0, 20.0, 5.0, 5.0]).unwrap_err();
        assert_eq!(err, FrameError::RegionOutsideDisplay);

        let err_neg = crop(&img, [0.0, 0.0], [-10.0, -10.0, 5.0, 5.0]).unwrap_err();
        assert_eq!(err_neg, FrameError::RegionOutsideDisplay);

        let err_nan = crop(&img, [0.0, 0.0], [f64::NAN, 0.0, 5.0, 5.0]).unwrap_err();
        assert_eq!(err_nan, FrameError::RegionOutsideDisplay);
    }

    #[test]
    fn crop_rejects_truncated_source_buffer() {
        let broken = Bgra {
            width: 10,
            height: 10,
            data: vec![0u8; 16],
        };
        let err = crop(&broken, [0.0, 0.0], [0.0, 0.0, 5.0, 5.0]).unwrap_err();
        assert_eq!(
            err,
            FrameError::BufferSizeMismatch {
                expected: 400,
                actual: 16
            }
        );
    }

    #[test]
    fn crop_extracts_valid_subregion() {
        let mut img = Bgra::black(4, 4).unwrap();
        // Paint pixel (2, 1) red in BGRA
        let idx = (4 + 2) * 4;
        img.data[idx..idx + 4].copy_from_slice(&[0, 0, 255, 255]);
        let sub = crop(&img, [0.0, 0.0], [2.0, 1.0, 2.0, 2.0]).unwrap();
        assert_eq!(sub.width, 2);
        assert_eq!(sub.height, 2);
        assert_eq!(&sub.data[0..4], &[0, 0, 255, 255]);
    }
}
