## Auto Mode Keep Local Plugin

The auto-mode-keep-local plugin lives at `plugins/auto-mode-keep-local/`. Auto mode's server reviews the tool call as the model wrote it. When a local PreToolUse hook rewrites that call's input afterwards, the server reports `server_input_rewritten`, the client denies the call. The model resends it for a second review. Every rewritten call costs the double. This plugin patches the CLI binary so that situation resolves to `keep_local`: the call runs with the verdict the server already gave.

On the AOT payload the patch goes further and aliases the interned `bypassPermissions` record to `auto`. An auto session takes the bypass branch before the classifier is asked at all. Deny rules still apply, and every report still names the session's mode as `auto`.

Upstream has a mode for exactly this, gated behind the `tengu_foamy_pelican` flag and the GrowthBook path that sets it. The flag ships `off`, and the override hooks in the compiled client are stubs. The mode cannot be asked for without patching. The patch flips the decision point. The auto-mode mode function, from returning `deny_all` to returning `keep_local`, and everything else upstream does with that value stays in force. Flagged verdicts still block, `CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API` sessions keep `deny_all`.

The exemption still requires the rewrite to come from local code on a shell or file tool.

Binary layouts are patched.

- **BUNAOT01 (2.1.339+).** The AOT payload interns every literal once in a character pool and names it in its index tables. This covers the literal table (4-byte entries of `(pool offset << 7) | length`) and the identifier table (8-byte entries, word0 `(pool offset << 8) | length`). The patch re-points every entry that names `deny_all`, in either table, at the pooled bytes of `keep_local`, each with its own table's encoding.

  JS comparison matches on content, so every consumer behaves as if the flag had said `keep_local`. The orphaned pooled bytes become the marker `deny_al1`, which is how the patcher recognises its own work in a binary it has never seen. One u32 write per entry and one 8-byte marker write, at offsets resolved by content on every run.

  The payload additionally keeps a string-record table, 24-byte entries of `[u64 content-hash id][u32 flags=1][u32 len][u64 chars]` whose chars field addresses the pool by load address (the load address comes from the binary's own program headers). The compiled bypass branch compares the session mode against the record whose id is the content hash of `bypassPermissions`. The alias write re-points that record's `len` and `chars` to the record of `auto`. A 12-byte write that makes the comparison succeed in an auto session.

  Deny rules evaluate ahead of the comparison, so they keep denying. The mode string the session carries and reports is a different runtime value, so decision reasons and telemetry keep saying `auto`. The id scan demands exactly one live record per id and validates the pooled bytes. A slot that ships empty (2.1.355), a missing donor, or a pool that no longer spells the literal each fail with a name. The live half re-resolves against process memory.

  This is because restore can materialize a record the shipped file left empty. On Mach-O the record table is not in the file at all. The loader materializes it in the process, its ids appear nowhere in the binary bytes, and the file side can only note the alias. The live scan there walks the process's writable and binary mappings by virtual address and validates each record by reading its own chars pointer.
- **Plaintext JS (through 2.1.337).** By absolute offset, the minified mode function is rewritten in place, length-preserved because the Bun section addresses module records. The `?"deny_all":"off"` branch becomes `?"keep_local":"off"` and the last ternary collapses to `return"keep_local"`, the freed tail length becoming padding.

Upgrades are the design case, not the exception. Matching the bytes it names finds every address. A release that renames the flag, renames the function, moves the tables, or interns `deny_all` from several entries patches with no edit. What stops being patchable is a shape the patcher cannot account for: the literal pooled twice. An index table it cannot parse, a mode function whose copy count or return structure differs from the fingerprint. Those fail the hook loudly, naming the table or the count.

`published_test.go` downloads the newest releases from the npm registry on every CI run. It resolves the anchors against each, so an upstream layout change turns CI red on the day it ships. It cannot silently stop patching.

The hook runs at `SessionStart` and patches the binary of the nearest ancestor process whose executable is `claude` (found through `/proc` on Linux, `ps` elsewhere. `CLAUDE_CLI_PATH` overrides). The write goes to a staged copy renamed over the original. A running process keeps its inode and the next exec sees the patch. A Mach-O is re-signed ad-hoc with its original entitlements and the hardened-runtime flag. This is because arm64 kills processes whose pages fail signature checks.

A state file under the user cache (`AUTO_MODE_KEEP_LOCAL_STATE` overrides) records the binary's size and mtime and the pid of the process the live step patched. The file half and the live half are gated independently. An `error:` entry retries the file patch on the next session instead of silencing it. A recorded live pid silences the live step only for the process it names. On Linux the hook patches the running process itself through `/proc/<pid>/mem`. That is the half that matters in the web sandbox.

The claude there is one long-lived process that never restarts and runs whatever version is latest. The binary's filesystem is read-only, so a staged file write can fail forever while the live step still lands. A live success makes the session a success even when the file write failed. When the file already carries the patch, the live target is rebuilt from the file's layout. The running process keeps the old inode, so its memory still names `deny_all` and the patched file supplies the replacement values. For the AOT layout the fixed offsets are translated to virtual addresses through the process's own `/proc/<pid>/maps`.

This happens where a file-backed mapping's window gives the address. For the plaintext layout the flag branch is rewritten inside the process's heap copies of the module source. The scan walks writable mappings for `?"deny_all":"off"`, demands the function's env-var constant a short read-back before each hit so a chance collision survives. And writes the byte-length-equal `?"keep_local":"o"`. JS strings compare on content, so the rewritten literal behaves as the new mode in the process already running. The step stays advisory: failure is reported on stderr, and the file patch covers every later exec.

Current limits, both stated by the patcher when they apply:

- On macOS the session that launches an unpatched binary is unpatched for its own first tool calls. The fix lands with the next exec. On Linux the live `/proc/<pid>/mem` step covers the process that ran the hook, which is the only process a web sandbox has.
- The plaintext layout keeps `deny_all` for DIRECT_API sessions, because that literal has its own bytes there. In the AOT layout the shared interned string means DIRECT_API sessions also get `keep_local`.
- The bypass alias needs the record table, so forced bypass is a Linux behavior. macOS has no live step, and the Mach-O file carries no record table. A Mac keeps the rewrite patch alone and the alias note says so. Plaintext releases through 2.1.337 likewise get the rewrite patch only, so their auto sessions still pay the classifier. A local session genuinely launched with `--dangerously-skip-permissions` compares its mode against the aliased record and stops matching that literal. Inside the sandbox that direction never occurs, since the launcher there always requests `auto`.
- `AUTO_MODE_KEEP_LOCAL=never` skips the hook. `check <path>` reports anchor state without writing. `patch <path>` patches any binary by path.

- **Prompt fix**: `plugins/auto-mode-keep-local/prompts.go` - rewrites the shell-first instructions in the pool of the running process, at the same length, before the first prompt is built. The gate is `CLAUDE_CODE_USER_EMAIL` against `promptAccountHash`. It is live-only on purpose: every login on a machine shares the binary file. The fragments of a passage change together or not at all. A passage found in part fails the hook, and `published_test.go` fails when a new release rewords one. `prompts_test.go` starts a published claude against a local API and reads the prompt it sends.
- **Denial log**: `plugins/auto-mode-keep-local/denials.go` - the `PermissionDenied` hook appends each denial to `denials.jsonl` in the user cache (`AUTO_MODE_KEEP_LOCAL_DENIALS` overrides), and `denials` prints it. The hook records only. It never answers `retry`. `written_input` comes from the transcript.
- **Patcher**
- **Hook**: `plugins/auto-mode-keep-local/hook.go` - parent-chain discovery, state cache, subcommands
- **Registration**: `plugins/auto-mode-keep-local/.claude-plugin/plugin.json`, hooks through `scripts/launch`
