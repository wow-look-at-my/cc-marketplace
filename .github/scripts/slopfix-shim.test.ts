import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const shim = resolve("plugins/slopfix/scripts/shim");
const tools = ["rm", "find", "truncate", "git", "docker"];

interface Plugin {
	bin: string;
	launchLog: string;
	toolLog: string;
	path: string;
}

// A copy of the plugin's shim layout, with a launch that records each call and
// real tools that record theirs. hasShim says whether the fake slopfix knows
// `shim`.
function plugin(hasShim: boolean): Plugin {
	const root = mkdtempSync(join(tmpdir(), "slopfix-shim-"));
	const bin = join(root, "bin");
	const scripts = join(root, "scripts");
	const real = join(root, "real");
	mkdirSync(bin);
	mkdirSync(scripts);
	mkdirSync(real);
	copyFileSync(shim, join(scripts, "shim"));
	chmodSync(join(scripts, "shim"), 0o755);
	const launchLog = join(root, "launch.log");
	const toolLog = join(root, "tool.log");
	writeFileSync(
		join(scripts, "launch"),
		`#!/bin/sh\nif [ "$2 $3" = "shim true" ]; then exit ${hasShim ? 0 : 1}; fi\necho "$SLOPFIX_SHIM_DIR|$*" >> '${launchLog}'\n`,
	);
	chmodSync(join(scripts, "launch"), 0o755);
	for (const t of tools) {
		symlinkSync("../scripts/shim", join(bin, t));
		writeFileSync(join(real, t), `#!/bin/sh\necho "$(basename "$0") $*" >> '${toolLog}'\n`);
		chmodSync(join(real, t), 0o755);
	}
	return { bin, launchLog, toolLog, path: `${bin}:${real}:/usr/bin:/bin` };
}

function run(p: Plugin, tool: string, args: string[]) {
	return spawnSync(join(p.bin, tool), args, { env: { ...process.env, PATH: p.path }, encoding: "utf8" });
}

const read = (f: string) => (existsSync(f) ? readFileSync(f, "utf8").trimEnd() : "");

const toSlopfix: Array<[string, string[]]> = [
	["rm", ["-rf", "build"]],
	["find", [".", "-name", "x", "-delete"]],
	["truncate", ["-s", "0", "log"]],
	["docker", ["compose", "restart", "web"]],
	["git", ["-C", "repo", "rm", "x"]],
	["git", ["add", "."]],
];

for (const [tool, args] of toSlopfix) {
	test(`${tool} ${args.join(" ")} goes through slopfix shim`, () => {
		const p = plugin(true);
		const res = run(p, tool, args);
		assert.equal(res.status, 0, res.stderr);
		assert.equal(read(p.launchLog), `${p.bin}|slopfix shim ${tool} ${args.join(" ")}`);
		assert.equal(read(p.toolLog), "");
	});
}

const straight: Array<[string, string[]]> = [
	["git", ["status"]],
	["git", ["-C", "repo", "log"]],
	["find", [".", "-name", "x"]],
	["docker", ["ps"]],
	["truncate", ["-s", "10", "f"]],
];

for (const [tool, args] of straight) {
	test(`${tool} ${args.join(" ")} skips slopfix and runs the real tool`, () => {
		const p = plugin(true);
		const res = run(p, tool, args);
		assert.equal(res.status, 0, res.stderr);
		assert.equal(read(p.launchLog), "");
		assert.equal(read(p.toolLog), `${tool} ${args.join(" ")}`);
	});
}

test("with no slopfix shim, a delete does nothing and fails loud", () => {
	const p = plugin(false);
	const res = run(p, "rm", ["keep"]);
	assert.equal(res.status, 127);
	assert.match(res.stderr, /did nothing/);
	assert.equal(read(p.toolLog), "");
});

test("with no slopfix shim, a call that deletes nothing runs the real tool and says so", () => {
	const p = plugin(false);
	const res = run(p, "docker", ["compose", "restart", "web"]);
	assert.equal(res.status, 0, res.stderr);
	assert.match(res.stderr, /runs without its slopfix rewrite/);
	assert.equal(read(p.toolLog), "docker compose restart web");
});
