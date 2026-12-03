// Package codex implements cartridge.Cartridge on top of the Codex CLI's
// "codex exec --json" protocol. Dandelion delegates codex-driver accounts
// through the same factory, passing any account-specific CODEX_HOME via
// RunSpec.Env.
//
// Codex's read-only sandbox still permits shell commands, so it cannot hold
// cartridge.ToolReadOnly. ToolReadExec uses read-only and ToolReadWrite uses
// workspace-write; both disable interactive approval through native config.
package codex
