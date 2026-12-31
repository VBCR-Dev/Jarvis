//! Single Gusset umbrella staticlib for Jarvis (R14).
//!
//! Combines DevCouncil's `dc-glob` engine (global handler + fnmatch opcodes +
//! `Counting<System>` global allocator) and Jarvis's `jarvis-safety` engine
//! (registered under the deterministic namespaced opcode
//! `component_opcode("jarvis.safety")`) into ONE `libgusset.a` archive.
//!
//! Go binaries in this suite may link only one Rust staticlib (`-lgusset`);
//! linking a second archive would duplicate `rust_eh_personality` and the
//! global allocator.

use std::sync::OnceLock;

use gusset_core::{BufferAlloc, JobContext, JobOutput, register_engine};

/// Re-export DevCouncil's init entry point so `libgusset.a` exports both
/// `devcouncil_gusset_init` and `jarvis_safety_gusset_init`.
pub use devcouncil_gusset_engine::devcouncil_gusset_init;

#[used]
static KEEP_DEVCOUNCIL_GUSSET_INIT: unsafe extern "C" fn() -> i32 = devcouncil_gusset_init;

/// Opcode of the `jarvis.safety` engine, which `jarvis_safety_gusset_init`
/// registers. It must differ from every opcode DevCouncil's init registers.
pub const OPCODE_JARVIS_SAFETY: u32 = jarvis_safety::COMPONENT_OPCODE;

/// Registers the `jarvis.safety` component engine on [`OPCODE_JARVIS_SAFETY`].
///
/// Idempotent: after the first successful registration, subsequent calls return
/// `0` without attempting to re-register the opcode.
#[unsafe(no_mangle)]
pub extern "C" fn jarvis_safety_gusset_init() -> i32 {
    static INIT: OnceLock<i32> = OnceLock::new();
    *INIT.get_or_init(|| {
        match register_engine(
            OPCODE_JARVIS_SAFETY,
            |ctx: &JobContext, input: &[u8]| -> Result<JobOutput, String> {
                ctx.check()
                    .map_err(|reason| format!("cancelled: {reason:?}"))?;
                let response = jarvis_safety::protocol::dispatch(input)?;
                let mut buf = Vec::new_in(BufferAlloc);
                buf.try_reserve_exact(response.len()).map_err(|err| {
                    format!(
                        "jarvis.safety output buffer allocation failed ({} bytes): {err}",
                        response.len()
                    )
                })?;
                buf.extend_from_slice(&response);
                Ok(JobOutput::Allocated(buf))
            },
        ) {
            Ok(()) => 0,
            Err(_) => 1,
        }
    })
}
