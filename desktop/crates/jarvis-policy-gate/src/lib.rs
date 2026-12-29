#![forbid(unsafe_code)]

//! Pure-Rust, zero-OS-dependency policy gate crate for Jarvis:
//! - Linear-time, bounded-budget, fail-closed shell deny scanner ([`deny`])
//! - Multi-codepoint grapheme cluster chunker at `TYPE_CHUNK = 20` UTF-16 units ([`events`])
//! - Deterministic `component_opcode("jarvis.policy_gate")` matching `gusset::component_opcode`

pub mod deny;
pub mod events;

pub use deny::{
    DEFAULT_MAX_STEPS, DenyDecision, MAX_SCAN_INPUT_BYTES, scan_shell_command,
    scan_shell_command_with_budget,
};
pub use events::{TYPE_CHUNK, clusters, type_chunks};

/// Deterministic nonzero engine opcode derived from a component namespace.
///
/// Uses 32-bit FNV-1a and maps 0 to 1, matching `gusset::component_opcode`.
pub const fn component_opcode(namespace: &str) -> u32 {
    let bytes = namespace.as_bytes();
    let mut hash: u32 = 0x811c_9dc5;
    let mut i = 0;
    while i < bytes.len() {
        hash ^= bytes[i] as u32;
        hash = hash.wrapping_mul(0x0100_0193);
        i += 1;
    }
    if hash == 0 { 1 } else { hash }
}

/// Namespaced Gusset opcode for Jarvis's pure-Rust policy gate.
pub const OPCODE_JARVIS_POLICY_GATE: u32 = component_opcode("jarvis.policy_gate");

/// Sub-operation tag for shell deny scanning in [`policy_gate_frame`].
pub const OP_SCAN_SHELL: u8 = 0x01;

/// Sub-operation tag for grapheme chunking in [`policy_gate_frame`].
pub const OP_TYPE_CHUNKS: u8 = 0x02;

/// Dispatches a framed `jarvis.policy_gate` request without panicking.
pub fn policy_gate_frame(input: &[u8]) -> Result<Vec<u8>, String> {
    if input.is_empty() {
        return Err("policy_gate: empty frame".to_string());
    }
    let op = input[0];
    if input.len() < 5 {
        return Err("policy_gate: truncated frame header".to_string());
    }
    let len = u32::from_le_bytes([input[1], input[2], input[3], input[4]]) as usize;
    let end = 5usize
        .checked_add(len)
        .filter(|&e| e == input.len())
        .ok_or_else(|| "policy_gate: frame length mismatch".to_string())?;
    let text = std::str::from_utf8(&input[5..end])
        .map_err(|e| format!("policy_gate: invalid UTF-8: {e}"))?;

    match op {
        OP_SCAN_SHELL => {
            let decision = scan_shell_command(text);
            if !decision.denied {
                return Ok(vec![0]);
            }
            let reason = decision.reason.as_deref().unwrap_or("denied");
            let reason_bytes = reason.as_bytes();
            let mut out = Vec::with_capacity(1 + 1 + 4 + reason_bytes.len());
            out.push(1);
            out.push(u8::from(decision.fail_closed));
            out.extend_from_slice(&(reason_bytes.len() as u32).to_le_bytes());
            out.extend_from_slice(reason_bytes);
            Ok(out)
        }
        OP_TYPE_CHUNKS => {
            let chunks = type_chunks(text);
            let mut out = Vec::new();
            out.extend_from_slice(&(chunks.len() as u32).to_le_bytes());
            for chunk in chunks {
                let b = chunk.as_bytes();
                out.extend_from_slice(&(b.len() as u32).to_le_bytes());
                out.extend_from_slice(b);
            }
            Ok(out)
        }
        other => Err(format!("policy_gate: unknown sub-op 0x{other:02x}")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn component_opcode_is_deterministic_and_nonzero() {
        assert_ne!(OPCODE_JARVIS_POLICY_GATE, 0);
        assert_eq!(
            OPCODE_JARVIS_POLICY_GATE,
            component_opcode("jarvis.policy_gate")
        );
        assert_ne!(
            OPCODE_JARVIS_POLICY_GATE,
            component_opcode("jarvis.other_gate")
        );
    }

    #[test]
    fn policy_gate_frame_handles_malformed_inputs_without_panicking() {
        assert!(policy_gate_frame(&[]).is_err());
        assert!(policy_gate_frame(&[OP_SCAN_SHELL, 1, 2]).is_err());
        assert!(policy_gate_frame(&[0x99, 0, 0, 0, 0]).is_err());
        assert!(policy_gate_frame(&[OP_SCAN_SHELL, 1, 0, 0, 0, 0xff]).is_err());
    }
}
