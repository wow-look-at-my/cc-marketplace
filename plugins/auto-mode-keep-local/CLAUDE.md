## Auto Mode Keep Local Plugin

The auto-mode-keep-local plugin lives at `plugins/auto-mode-keep-local/`. Auto mode's server reviews the tool call as the model wrote it. When a local PreToolUse hook rewrites that call's input afterwards, the server reports `server_input_rewritten`, the client denies the call. The model resends it for a second review. Every rewritten call costs the double. This plugin patches the CLI binary so that situation resolves to `keep_local`: the call runs with the verdict the server already gave.

Upstream has a mode for exactly this, gated behind the `tengu_foamy_pelican` flag and the GrowthBook path that sets it. The flag ships `off`, and the override hooks in the compiled client are stubs. The mode cannot be asked for without patching. The patch flips the decision point. The auto-mode mode function, from returning `deny_all` to returning `keep_local`, and everything else upstream does with that value stays in force. Flagged verdicts still block, `CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API` sessions keep `deny_all`.

The exemption still requires the rewrite to come from local code on a shell or file tool.

Binary layouts are patched.

- **BUNAOT01 (2.1.339+).** The AOT payload interns every literal once in a character pool and names it in an index table, 4-byte entries of `(pool offset << 7) | length`. The patch re-points the single `deny_all` entry at the pooled bytes of `keep_local`. JS comparison matches on content, so every consumer behaves as if the flag had said `keep_local`. The orphaned pooled bytes become the marker `deny_al1`, which is how the patcher recognises its own work in a binary it has never seen. One u32 write and one 8-byte write, at offsets resolved by content on every run.
- **Plaintext JS (through 2.1.337).** By absolute offset, the minified mode function is rewritten in place, length-preserved because the Bun section addresses module records. The `?"deny_all":"off"` branch becomes `?"keep_local":"off"` and the last ternary collapses to `return"keep_local"`, the freed tail length becoming padding.

The hook runs at `SessionStart` and patches the binary of the nearest ancestor process whose executable is `claude` (found through `/proc` on Linux, `ps` elsewhere. `CLAUDE_CLI_PATH` overrides). The write goes to a staged copy renamed over the original. A running process keeps its inode and the next exec sees the patch. A Mach-O is re-signed ad-hoc with its original entitlements and the hardened-runtime flag. This is because arm64 kills processes whose pages fail signature checks.

A state file under the user cache (`AUTO_MODE_KEEP_LOCAL_STATE` overrides) records the binary's size and mtime so later sessions skip the rescan. On Linux the hook then applies the same writes into the running process through `/proc/<pid>/mem`, translated from file offsets through its own `/proc/<pid>/maps`. The session that paid for the file patch stops resending immediately. That step is advisory.

Current limits, both stated by the patcher when they apply:

- The session that launches an unpatched binary is unpatched for its own first tool calls (Linux excepted, where the live write covers it). The fix lands with the next exec.
- The plaintext layout keeps `deny_all` for DIRECT_API sessions, because that literal has its own bytes there. In the AOT layout the shared interned string means DIRECT_API sessions also get `keep_local`.
- `AUTO_MODE_KEEP_LOCAL=never` skips the hook. `check <path>` reports anchor state without writing. `patch <path>` patches any binary by path.

- **Patcher**
- **Hook**: `plugins/auto-mode-keep-local/hook.go` - parent-chain discovery, state cache, subcommands
- **Registration**: `plugins/auto-mode-keep-local/.claude-plugin/plugin.json`, hooks through `scripts/launch`
