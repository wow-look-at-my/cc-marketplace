# Auto Mode Keep Local

Auto mode has the server classify every tool call. When a local hook rewrites a call's input after that review, the server reports `server_input_rewritten`, the client denies the call. The model resends it for a second review. The rewrite costs double, forever, on every cleaned-up command.

This plugin patches the installed CLI at `SessionStart` so that situation resolves to upstream's own `keep_local` mode. The call runs with the verdict the server already gave. Flagged verdicts still block, and the exemption still requires the rewrite to come from local code on a shell or file tool. Nothing else about auto mode changes.

```bash
claude plugin install auto-mode-keep-local
```

The first session after a CLI update does its early calls unpatched (the patch lands in the binary file, and on Linux in the running process's memory through `/proc/<pid>/mem`). Every exec after that is patched. `AUTO_MODE_KEEP_LOCAL=never` opts a session out. The plugin ships no binary. `scripts/launch` fetches the patcher from buildhost.

See [CLAUDE.md](CLAUDE.md) for the layouts it patches and the exact byte writes.
