//! Pure-Rust request/response wire protocol for the `jarvis.safety` Gusset
//! component opcode.
//!
//! Frame format: JSON-encoded [`SafetyRequest`] -> JSON-encoded [`SafetyResponse`].
//! Keeping the dispatcher in pure Rust (`unsafe_code = "forbid"`) lets the
//! Gusset umbrella archive invoke [`dispatch`] and write the returned bytes
//! into a `gusset::BufferAlloc` vector with `try_reserve_exact`.

use serde::{Deserialize, Serialize};

use crate::deny::{DenyDecision, check_text};
use crate::frame::{Bgra, crop};
use crate::privacy::{
    AxNode, CapturePlan, CaptureScope, TargetBinding, WindowInfo, black_out, plan_capture,
    visible_password_manager_rects,
};
use crate::typing::{TYPE_CHUNK, type_chunks};

/// Request envelope dispatched over the `jarvis.safety` Gusset opcode.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "op", rename_all = "snake_case")]
pub enum SafetyRequest {
    /// Scan text against POSIX and Windows fail-closed hard-deny rules.
    DenyScan { text: String },
    /// Split text into grapheme-safe UTF-16 chunks (`limit` defaults to `TYPE_CHUNK`).
    TypeChunks {
        text: String,
        #[serde(default)]
        limit: Option<usize>,
    },
    /// Compute pre-grab + post-grab password-manager and unfocused web password
    /// field masking rectangles.
    PrivacyPlan {
        scope: CaptureScope,
        display_bounds: [f64; 4],
        #[serde(default)]
        windows_before: Vec<WindowInfo>,
        #[serde(default)]
        windows_after: Vec<WindowInfo>,
        #[serde(default)]
        ax_nodes: Vec<AxNode>,
        #[serde(default = "default_true")]
        hide_password_managers: bool,
    },
    /// Mask `hide` rectangles on a raw packed pixel buffer (`channels` = 3 or 4).
    MaskFrame {
        width: u32,
        height: u32,
        channels: usize,
        region: [f64; 4],
        hide: Vec<[f64; 4]>,
        pixels: Vec<u8>,
    },
    /// Non-panicking BGRA staging readback + optional crop.
    ReadbackCrop {
        width: u32,
        height: u32,
        row_pitch: usize,
        origin: [f64; 2],
        region: [f64; 4],
        src: Vec<u8>,
    },
}

fn default_true() -> bool {
    true
}

/// Response envelope returned over the `jarvis.safety` Gusset opcode.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum SafetyResponse {
    DenyScan(DenyDecision),
    TypeChunks {
        chunks: Vec<String>,
    },
    PrivacyPlan {
        plan: CapturePlan,
        /// Final union of pre-grab vaults, post-grab vaults, and unfocused web
        /// password fields clipped to `plan.region`.
        hide_rects: Vec<[f64; 4]>,
    },
    MaskFrame {
        pixels: Vec<u8>,
    },
    ReadbackCrop {
        width: u32,
        height: u32,
        data: Vec<u8>,
    },
}

/// Dispatches a serialized [`SafetyRequest`] and returns serialized [`SafetyResponse`] bytes.
pub fn dispatch(input: &[u8]) -> Result<Vec<u8>, String> {
    let req: SafetyRequest = serde_json::from_slice(input)
        .map_err(|e| format!("jarvis.safety: invalid request: {e}"))?;
    let resp = handle(req)?;
    serde_json::to_vec(&resp).map_err(|e| format!("jarvis.safety: encode response: {e}"))
}

/// Executes a typed [`SafetyRequest`].
pub fn handle(req: SafetyRequest) -> Result<SafetyResponse, String> {
    match req {
        SafetyRequest::DenyScan { text } => Ok(SafetyResponse::DenyScan(check_text(&text))),
        SafetyRequest::TypeChunks { text, limit } => Ok(SafetyResponse::TypeChunks {
            chunks: type_chunks(&text, limit.unwrap_or(TYPE_CHUNK)),
        }),
        SafetyRequest::PrivacyPlan {
            scope,
            display_bounds,
            windows_before,
            windows_after,
            ax_nodes,
            hide_password_managers,
        } => {
            let plan = plan_capture(
                &scope,
                display_bounds,
                &windows_before,
                hide_password_managers,
            )
            .map_err(|r| format!("jarvis.safety: capture refused: {r:?}"))?;
            let binding: Option<TargetBinding> = scope.binding();
            let target_pid = plan.target_pid;
            let hide_rects = plan.hidden_after_grab_with_fields(
                || visible_password_manager_rects(&windows_after, target_pid),
                &ax_nodes,
                binding,
            );
            Ok(SafetyResponse::PrivacyPlan { plan, hide_rects })
        }
        SafetyRequest::MaskFrame {
            width,
            height,
            channels,
            region,
            hide,
            mut pixels,
        } => {
            if channels != 3 && channels != 4 {
                return Err(format!(
                    "jarvis.safety: unsupported channel count {channels} (want 3 or 4)"
                ));
            }
            let expected = (width as usize)
                .checked_mul(height as usize)
                .and_then(|n| n.checked_mul(channels))
                .ok_or_else(|| "jarvis.safety: frame size overflow".to_string())?;
            if pixels.len() != expected {
                return Err(format!(
                    "jarvis.safety: pixel buffer length {} != expected {}",
                    pixels.len(),
                    expected
                ));
            }
            black_out(&mut pixels, width, height, channels, region, &hide);
            Ok(SafetyResponse::MaskFrame { pixels })
        }
        SafetyRequest::ReadbackCrop {
            width,
            height,
            row_pitch,
            origin,
            region,
            src,
        } => {
            let frame = Bgra::from_rows(width, height, row_pitch, &src)
                .map_err(|e| format!("jarvis.safety: {e}"))?;
            let cropped =
                crop(&frame, origin, region).map_err(|e| format!("jarvis.safety: {e}"))?;
            Ok(SafetyResponse::ReadbackCrop {
                width: cropped.width,
                height: cropped.height,
                data: cropped.data,
            })
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn dispatch_round_trips_deny_and_chunks() {
        let req = serde_json::to_vec(&SafetyRequest::DenyScan {
            text: "rm -rf /".into(),
        })
        .unwrap();
        let raw = dispatch(&req).unwrap();
        let resp: SafetyResponse = serde_json::from_slice(&raw).unwrap();
        match resp {
            SafetyResponse::DenyScan(d) => assert!(d.denied),
            other => panic!("unexpected response: {other:?}"),
        }

        let req = serde_json::to_vec(&SafetyRequest::TypeChunks {
            text: format!("{}e\u{0301}", "a".repeat(19)),
            limit: None,
        })
        .unwrap();
        let raw = dispatch(&req).unwrap();
        let resp: SafetyResponse = serde_json::from_slice(&raw).unwrap();
        match resp {
            SafetyResponse::TypeChunks { chunks } => {
                assert_eq!(chunks.len(), 2);
                assert_eq!(chunks[1], "e\u{0301}");
            }
            other => panic!("unexpected response: {other:?}"),
        }
    }

    #[test]
    fn dispatch_returns_structured_error_on_short_frame() {
        let req = serde_json::to_vec(&SafetyRequest::ReadbackCrop {
            width: 4,
            height: 4,
            row_pitch: 16,
            origin: [0.0, 0.0],
            region: [0.0, 0.0, 4.0, 4.0],
            src: vec![0u8; 8],
        })
        .unwrap();
        let err = dispatch(&req).unwrap_err();
        assert!(err.contains("short texture readback"), "{err}");
    }
}
