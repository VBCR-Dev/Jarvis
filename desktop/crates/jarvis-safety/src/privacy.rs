//! Process-pinned capture planning and pre-encode privacy masking.
//!
//! Ported from Freefall's `privacy.rs` and PR #3608:
//! - [`TargetBinding`] pins a target app by `(pid, start_time)` to prevent PID reuse.
//! - [`CapturePlan`] computes keep/hide rectangles and [`CapturePlan::hidden_after_grab`]
//!   unions pre-grab and post-grab password-manager rectangles so a vault opening
//!   during the grab is still blacked out before image encoding.
//! - [`web_password_rects`] masks both focused and unfocused web password fields
//!   (padded by [`WEB_PASSWORD_FIELD_PAD`]) before encoding.

use serde::{Deserialize, Serialize};

/// Padding in global points added on every side of each web password field
/// before blackout (focus rings, borders, rounding; Freefall PR #3608).
pub const WEB_PASSWORD_FIELD_PAD: f64 = 4.0;

/// Padding in global points around the target app's bounding box in Private mode.
pub const CROP_PADDING_PT: f64 = 8.0;

/// One app instance. A PID alone can be reused; `start_time` pins it.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct TargetBinding {
    pub pid: u32,
    /// OS process start time (Windows: creation FILETIME, Linux: /proc start ticks, macOS: start sec/usec).
    pub start_time: u64,
}

/// Capture scope: full display or pinned to one app instance.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "mode", rename_all = "snake_case")]
pub enum CaptureScope {
    FullScreen {
        display: u32,
    },
    Private {
        display: u32,
        binding: TargetBinding,
        name: String,
    },
}

impl CaptureScope {
    pub fn binding(&self) -> Option<TargetBinding> {
        match self {
            CaptureScope::Private { binding, .. } => Some(*binding),
            CaptureScope::FullScreen { .. } => None,
        }
    }

    pub fn display(&self) -> u32 {
        match self {
            CaptureScope::FullScreen { display } | CaptureScope::Private { display, .. } => {
                *display
            }
        }
    }
}

/// A top-level window as reported by the host OS broker, rect in global points.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct WindowInfo {
    pub owner: TargetBinding,
    #[serde(default)]
    pub exe: String,
    #[serde(default)]
    pub title: String,
    pub rect: [f64; 4],
    pub on_screen: bool,
    #[serde(default = "default_true")]
    pub opaque: bool,
}

fn default_true() -> bool {
    true
}

/// Minimal accessibility node metadata for masking focused and unfocused
/// password fields (Freefall PR #3608).
#[derive(Debug, Clone, PartialEq, Default, Serialize, Deserialize)]
pub struct AxNode {
    pub role: String,
    #[serde(default)]
    pub secure: bool,
    #[serde(default)]
    pub focused: bool,
    #[serde(default)]
    pub owner: Option<TargetBinding>,
    /// Bounding rectangle `[x, y, w, h]` in global points.
    pub rect: [f64; 4],
    #[serde(default)]
    pub children: Vec<AxNode>,
}

/// Capture plan deciding what region is captured and which rectangles are
/// blacked out before PNG/JPEG encoding.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct CapturePlan {
    /// Area captured, `[x, y, w, h]` in global points.
    pub region: [f64; 4],
    /// Private mode: everything outside these rects (global points) is blacked out.
    pub keep: Option<Vec<[f64; 4]>>,
    /// Private mode: number of the target's windows in the frame.
    pub windows: Option<u32>,
    /// Visible parts of password-manager windows (global points), read before
    /// the grab, to black out before encoding.
    pub hide: Vec<[f64; 4]>,
    /// Private mode: the bound target's PID. `None` in full screen.
    pub target_pid: Option<u32>,
    /// When true, the caller re-queries password-manager windows right after
    /// the pixel grab and blacks out the union of both sets.
    pub hide_password_managers: bool,
}

impl CapturePlan {
    /// Returns `self.hide` unioned with what `now` (queried after the grab)
    /// finds inside `self.region`.
    pub fn hidden_after_grab(&self, now: impl FnOnce() -> Vec<[f64; 4]>) -> Vec<[f64; 4]> {
        let mut hide = self.hide.clone();
        if self.hide_password_managers {
            hide.extend(hidden_rects(&now(), self.region));
        }
        hide
    }

    /// Returns `hidden_after_grab(now)` plus padded rectangles for all secure
    /// (focused or unfocused) web password fields in `ax_roots`.
    pub fn hidden_after_grab_with_fields(
        &self,
        now: impl FnOnce() -> Vec<[f64; 4]>,
        ax_roots: &[AxNode],
        binding: Option<TargetBinding>,
    ) -> Vec<[f64; 4]> {
        let mut hide = self.hidden_after_grab(now);
        hide.extend(web_password_rects(ax_roots, binding, self.region));
        hide
    }
}

/// Password managers and system password windows, by executable stem
/// (case and punctuation ignored).
pub const PASSWORD_MANAGER_APPS: &[&str] = &[
    "1password",
    "bitwarden",
    "keepassxc",
    "keepass",
    "dashlane",
    "lastpass",
    "protonpass",
    // Windows: credential prompt (Windows Security).
    "credentialuibroker",
    // Linux: GNOME Passwords and Keys, its prompt, KDE Wallet Manager.
    "seahorse",
    "gcrprompter",
    "kwalletmanager",
];

/// System password windows owned by a general process, matched by exact
/// squashed window title and owner executable prefix.
pub const PASSWORD_MANAGER_TITLES: &[(&str, &str)] = &[
    ("explorer", "credentialmanager"),
    ("seahorse", "passwordsandkeys"),
    ("kwalletd", "kdewallet"),
];

fn squash(s: &str) -> String {
    s.chars()
        .filter(|c| c.is_alphanumeric())
        .flat_map(char::to_lowercase)
        .collect()
}

/// Returns whether a window belongs to a password manager.
pub fn is_password_manager(exe: &str, title: &str) -> bool {
    let file = exe.rsplit(['/', '\\']).next().unwrap_or(exe);
    let stem = file
        .strip_suffix(".exe")
        .or_else(|| file.strip_suffix(".EXE"))
        .unwrap_or(file);
    let app = squash(stem);
    if !app.is_empty() && PASSWORD_MANAGER_APPS.iter().any(|m| app.starts_with(m)) {
        return true;
    }
    let title = squash(title);
    PASSWORD_MANAGER_TITLES
        .iter()
        .any(|(owner, t)| app.starts_with(owner) && title == *t)
}

/// Intersects two `[x, y, w, h]` rectangles, returning `None` if empty or non-finite.
pub fn intersect(a: [f64; 4], b: [f64; 4]) -> Option<[f64; 4]> {
    if !a.iter().all(|v| v.is_finite()) || !b.iter().all(|v| v.is_finite()) {
        return None;
    }
    let x1 = a[0].max(b[0]);
    let y1 = a[1].max(b[1]);
    let x2 = (a[0] + a[2]).min(b[0] + b[2]);
    let y2 = (a[1] + a[3]).min(b[1] + b[3]);
    (x2 > x1 && y2 > y1).then_some([x1, y1, x2 - x1, y2 - y1])
}

/// Clips `hide` rectangles to `display`.
pub fn hidden_rects(hide: &[[f64; 4]], display: [f64; 4]) -> Vec<[f64; 4]> {
    hide.iter().filter_map(|r| intersect(*r, display)).collect()
}

/// Returns `rect` minus every rectangle in `above` as non-overlapping pieces.
pub fn visible_parts(rect: [f64; 4], above: &[[f64; 4]]) -> Vec<[f64; 4]> {
    let mut parts = vec![rect];
    for hole in above {
        let mut next = Vec::with_capacity(parts.len() + 3);
        for p in parts {
            let Some([hx, hy, hw, hh]) = intersect(p, *hole) else {
                next.push(p);
                continue;
            };
            let [x, y, w, h] = p;
            if hy > y {
                next.push([x, y, w, hy - y]);
            }
            if hy + hh < y + h {
                next.push([x, hy + hh, w, y + h - (hy + hh)]);
            }
            if hx > x {
                next.push([x, hy, hx - x, hh]);
            }
            if hx + hw < x + w {
                next.push([hx + hw, hy, x + w - (hx + hw), hh]);
            }
        }
        parts = next;
    }
    parts
}

/// Computes the visible parts of password-manager windows in front-to-back order.
pub fn visible_vaults_for<W>(
    front_to_back: &[W],
    is_vault: impl Fn(&W) -> bool,
    covers: impl Fn(&W) -> bool,
    is_target: impl Fn(&W) -> bool,
    scoped_to_target: bool,
    rect: impl Fn(&W) -> [f64; 4],
) -> Vec<[f64; 4]> {
    let mut out = Vec::new();
    let mut above: Vec<[f64; 4]> = Vec::new();
    let mut above_target: Vec<[f64; 4]> = Vec::new();
    for w in front_to_back {
        let target = scoped_to_target && is_target(w);
        if is_vault(w) {
            out.extend(visible_parts(
                rect(w),
                if target { &above_target } else { &above },
            ));
        }
        if covers(w) {
            above.push(rect(w));
            if target {
                above_target.push(rect(w));
            }
        }
    }
    out
}

/// Convenience wrapper for [`visible_vaults_for`] in full-screen scope.
pub fn visible_vaults<W>(
    front_to_back: &[W],
    is_vault: impl Fn(&W) -> bool,
    covers: impl Fn(&W) -> bool,
    rect: impl Fn(&W) -> [f64; 4],
) -> Vec<[f64; 4]> {
    visible_vaults_for(front_to_back, is_vault, covers, |_| false, false, rect)
}

/// Computes visible password-manager rectangles from a front-to-back slice of [`WindowInfo`].
pub fn visible_password_manager_rects(
    front_to_back: &[WindowInfo],
    target_pid: Option<u32>,
) -> Vec<[f64; 4]> {
    visible_vaults_for(
        front_to_back,
        |w| w.on_screen && is_password_manager(&w.exe, &w.title),
        |w| w.on_screen && w.opaque,
        |w| target_pid.is_some_and(|pid| w.owner.pid == pid),
        target_pid.is_some(),
        |w| w.rect,
    )
}

/// Collects padded bounding rectangles for all secure/password accessibility
/// fields (including **unfocused** web password fields, Freefall PR #3608)
/// clipped to `region`.
pub fn web_password_rects(
    roots: &[AxNode],
    binding: Option<TargetBinding>,
    region: [f64; 4],
) -> Vec<[f64; 4]> {
    fn is_password_node(n: &AxNode) -> bool {
        if n.secure {
            return true;
        }
        let role = n.role.to_ascii_lowercase();
        matches!(
            role.as_str(),
            "password" | "password_field" | "password_text" | "secure_text_field" | "secure"
        )
    }

    fn walk(n: &AxNode, binding: Option<TargetBinding>, region: [f64; 4], out: &mut Vec<[f64; 4]>) {
        if let (Some(want), Some(owner)) = (binding, n.owner)
            && owner != want
        {
            return;
        }
        if is_password_node(n) {
            let [x, y, w, h] = n.rect;
            if w > 0.0 && h > 0.0 {
                let padded = [
                    x - WEB_PASSWORD_FIELD_PAD,
                    y - WEB_PASSWORD_FIELD_PAD,
                    w + 2.0 * WEB_PASSWORD_FIELD_PAD,
                    h + 2.0 * WEB_PASSWORD_FIELD_PAD,
                ];
                if let Some(clipped) = intersect(padded, region) {
                    out.push(clipped);
                }
            }
            return;
        }
        for child in &n.children {
            walk(child, binding, region, out);
        }
    }

    let mut out = Vec::new();
    for root in roots {
        walk(root, binding, region, &mut out);
    }
    out
}

/// Blacks out `hide` (global points) in a packed pixel buffer (`width` x `height`,
/// `channels` bytes per pixel, rows top-first). Rounded outward so no edge of a
/// hidden window or password field survives.
pub fn black_out(
    pixels: &mut [u8],
    width: u32,
    height: u32,
    channels: usize,
    region: [f64; 4],
    hide: &[[f64; 4]],
) {
    if region[2] <= 0.0 || region[3] <= 0.0 || channels == 0 {
        return;
    }
    let sx = width as f64 / region[2];
    let sy = height as f64 / region[3];
    for r in hide {
        let Some([x, y, w, h]) = intersect(*r, region) else {
            continue;
        };
        let x0 = (((x - region[0]) * sx).floor().max(0.0) as usize).min(width as usize);
        let y0 = (((y - region[1]) * sy).floor().max(0.0) as usize).min(height as usize);
        let x1 = (((x + w - region[0]) * sx).ceil().max(0.0) as usize).min(width as usize);
        let y1 = (((y + h - region[1]) * sy).ceil().max(0.0) as usize).min(height as usize);
        for row in y0..y1 {
            let start = (row * width as usize + x0) * channels;
            let end = (row * width as usize + x1) * channels;
            if let Some(line) = pixels.get_mut(start..end) {
                line.fill(0);
                // Keep alpha opaque (255) for 4-channel RGBA/BGRA buffers so
                // blacked-out areas render as solid black in PNG/JPEG.
                if channels == 4 {
                    for px in line.as_chunks_mut::<4>().0 {
                        px[3] = 255;
                    }
                }
            }
        }
    }
}

/// Capture refusal reasons in Private mode.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub enum Refusal {
    /// Private mode and the target has no on-screen window: capture nothing.
    NoTargetWindow,
}

/// Plans what one frame may show and which password-manager rectangles to hide.
pub fn plan_capture(
    scope: &CaptureScope,
    display_bounds: [f64; 4],
    windows: &[WindowInfo],
    hide_password_managers: bool,
) -> Result<CapturePlan, Refusal> {
    match scope {
        CaptureScope::FullScreen { .. } => {
            let hide = if hide_password_managers {
                hidden_rects(
                    &visible_password_manager_rects(windows, None),
                    display_bounds,
                )
            } else {
                Vec::new()
            };
            Ok(CapturePlan {
                region: display_bounds,
                keep: None,
                windows: None,
                hide,
                target_pid: None,
                hide_password_managers,
            })
        }
        CaptureScope::Private { binding, .. } => {
            let mine: Vec<[f64; 4]> = windows
                .iter()
                .filter(|w| {
                    w.owner == *binding && w.on_screen && w.rect[2] > 0.0 && w.rect[3] > 0.0
                })
                .filter_map(|w| intersect(w.rect, display_bounds))
                .collect();
            if mine.is_empty() {
                return Err(Refusal::NoTargetWindow);
            }
            let (mut x1, mut y1, mut x2, mut y2) = (f64::MAX, f64::MAX, f64::MIN, f64::MIN);
            for r in &mine {
                x1 = x1.min(r[0]);
                y1 = y1.min(r[1]);
                x2 = x2.max(r[0] + r[2]);
                y2 = y2.max(r[1] + r[3]);
            }
            let p = CROP_PADDING_PT;
            let region = intersect(
                [x1 - p, y1 - p, x2 - x1 + 2.0 * p, y2 - y1 + 2.0 * p],
                display_bounds,
            )
            .ok_or(Refusal::NoTargetWindow)?;
            let hide = if hide_password_managers {
                hidden_rects(
                    &visible_password_manager_rects(windows, Some(binding.pid)),
                    region,
                )
            } else {
                Vec::new()
            };
            Ok(CapturePlan {
                region,
                windows: Some(mine.len() as u32),
                keep: Some(mine),
                hide,
                target_pid: Some(binding.pid),
                hide_password_managers,
            })
        }
    }
}

/// Answers whether a PID is still the same process instance.
pub trait ProcessProbe {
    fn start_time(&self, pid: u32) -> Option<u64>;
}

/// Latches on the first foreign frame or PID reuse in Private mode.
#[derive(Debug, Clone)]
pub struct FrameGuard {
    binding: Option<TargetBinding>,
    tripped: Option<String>,
}

impl FrameGuard {
    pub fn new(scope: &CaptureScope) -> Self {
        Self {
            binding: scope.binding(),
            tripped: None,
        }
    }

    pub fn tripped(&self) -> Option<&str> {
        self.tripped.as_deref()
    }

    pub fn allow(&mut self, owner: Option<TargetBinding>, probe: &dyn ProcessProbe) -> bool {
        if self.tripped.is_some() {
            return false;
        }
        let Some(binding) = self.binding else {
            return true;
        };
        let why = if owner != Some(binding) {
            Some("frame not from the bound target")
        } else if probe.start_time(binding.pid) != Some(binding.start_time) {
            Some("target exited or its pid was reused")
        } else {
            None
        };
        if let Some(why) = why {
            self.tripped = Some(why.to_string());
            return false;
        }
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    struct FixedProbe(Option<u64>);
    impl ProcessProbe for FixedProbe {
        fn start_time(&self, _pid: u32) -> Option<u64> {
            self.0
        }
    }

    #[test]
    fn password_manager_detection_matches_apps_and_system_titles() {
        assert!(is_password_manager("/usr/bin/1password", "1Password"));
        assert!(is_password_manager("Bitwarden.exe", "Vault"));
        assert!(is_password_manager("/usr/bin/keepassxc", "db.kdbx"));
        assert!(is_password_manager(
            "CredentialUIBroker.exe",
            "Windows Security"
        ));
        assert!(is_password_manager("explorer.exe", "Credential Manager"));
        assert!(is_password_manager("seahorse", "Passwords and Keys"));
        assert!(is_password_manager("kwalletd5", "KDE Wallet"));
        // A browser page with "Credential Manager" in its title is NOT matched.
        assert!(!is_password_manager("chrome", "Credential Manager - Docs"));
        assert!(!is_password_manager("jarvis-bank", "Diagnostic bank"));
    }

    #[test]
    fn hidden_after_grab_unions_pre_and_post_grab_vaults() {
        let target = TargetBinding {
            pid: 100,
            start_time: 999,
        };
        let vault_before = WindowInfo {
            owner: TargetBinding {
                pid: 200,
                start_time: 1000,
            },
            exe: "1password".into(),
            title: "1Password".into(),
            rect: [10.0, 10.0, 30.0, 20.0],
            on_screen: true,
            opaque: true,
        };
        let plan = plan_capture(
            &CaptureScope::FullScreen { display: 0 },
            [0.0, 0.0, 100.0, 100.0],
            &[vault_before],
            true,
        )
        .unwrap();
        assert_eq!(plan.hide, vec![[10.0, 10.0, 30.0, 20.0]]);

        // Another password manager pops up during the pixel grab!
        let union = plan.hidden_after_grab(|| vec![[50.0, 50.0, 20.0, 20.0]]);
        assert_eq!(
            union,
            vec![[10.0, 10.0, 30.0, 20.0], [50.0, 50.0, 20.0, 20.0]]
        );

        // Also check unfocused web password field masking (Freefall PR #3608).
        let ax = vec![AxNode {
            role: "web_area".into(),
            secure: false,
            focused: false,
            owner: Some(target),
            rect: [0.0, 0.0, 100.0, 100.0],
            children: vec![AxNode {
                role: "text_field".into(),
                secure: true,
                focused: false, // unfocused!
                owner: Some(target),
                rect: [20.0, 70.0, 40.0, 10.0],
                children: vec![],
            }],
        }];
        let all = plan.hidden_after_grab_with_fields(
            || vec![[50.0, 50.0, 20.0, 20.0]],
            &ax,
            Some(target),
        );
        assert_eq!(all.len(), 3);
        // Padded by 4.0 on each side: [16, 66, 48, 18]
        assert_eq!(all[2], [16.0, 66.0, 48.0, 18.0]);
    }

    #[test]
    fn black_out_zeroes_rgb_and_keeps_opaque_alpha() {
        let mut pixels = vec![200u8; 10 * 10 * 4];
        black_out(
            &mut pixels,
            10,
            10,
            4,
            [0.0, 0.0, 10.0, 10.0],
            &[[2.0, 2.0, 3.0, 3.0]],
        );
        // Inside masked rect -> [0, 0, 0, 255]
        let inside = (3 * 10 + 3) * 4;
        assert_eq!(&pixels[inside..inside + 4], &[0, 0, 0, 255]);
        // Outside masked rect -> untouched [200, 200, 200, 200]
        assert_eq!(&pixels[0..4], &[200, 200, 200, 200]);
    }

    #[test]
    fn frame_guard_latches_on_pid_reuse() {
        let binding = TargetBinding {
            pid: 42,
            start_time: 12345,
        };
        let scope = CaptureScope::Private {
            display: 0,
            binding,
            name: "bank".into(),
        };
        let mut guard = FrameGuard::new(&scope);
        assert!(guard.allow(Some(binding), &FixedProbe(Some(12345))));
        assert!(!guard.allow(Some(binding), &FixedProbe(Some(99999))));
        assert!(guard.tripped().is_some());
        // Latched: subsequent good probes still refused.
        assert!(!guard.allow(Some(binding), &FixedProbe(Some(12345))));
    }
}
