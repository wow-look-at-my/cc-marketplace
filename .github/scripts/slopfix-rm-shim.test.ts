import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const shim = resolve("plugins/slopfix/bin/rm");

// A recycler that records its arguments, one per line, in a log file.
function recorder(): { dir: string; log: string } {
	const dir = mkdtempSync(join(tmpdir(), "rm-shim-"));
	const log = join(dir, "log");
	writeFileSync(join(dir, "recycler"), `#!/bin/sh\nprintf '%s\\n' "$@" >> '${log}'\n`);
	chmodSync(join(dir, "recycler"), 0o755);
	return { dir, log };
}

function run(args: string[], path: string) {
	return spawnSync(shim, args, { env: { ...process.env, PATH: path }, encoding: "utf8" });
}

const cases: Array<[string[], string[]]> = [
	[["-rf", "build"], ["trash", "build"]],
	[["a b", "c"], ["trash", "a b", "c"]],
	[["--", "-x", "y"], ["trash", "--", "-x", "y"]],
	[["-r", "--force", "--", "-z"], ["trash", "--", "-z"]],
];

for (const [args, want] of cases) {
	test(`rm ${args.join(" ")} hands its paths to recycler trash`, () => {
		const r = recorder();
		const res = run(args, `${r.dir}:/usr/bin:/bin`);
		assert.equal(res.status, 0, res.stderr);
		assert.deepEqual(readFileSync(r.log, "utf8").trimEnd().split("\n"), want);
	});
}

test("rm -f with no operand does nothing and succeeds, like rm", () => {
	const r = recorder();
	assert.equal(run(["-f"], `${r.dir}:/usr/bin:/bin`).status, 0);
});

test("rm with no operand fails, like rm", () => {
	const r = recorder();
	const res = run([], `${r.dir}:/usr/bin:/bin`);
	assert.equal(res.status, 1);
	assert.match(res.stderr, /missing operand/);
});

test("with no recycler, rm deletes nothing and fails loud", () => {
	const dir = mkdtempSync(join(tmpdir(), "rm-shim-"));
	const target = join(dir, "keep");
	writeFileSync(target, "x");
	const res = run([target], "/usr/bin:/bin");
	assert.equal(res.status, 127);
	assert.match(res.stderr, /recycler is not installed/);
	assert.equal(readFileSync(target, "utf8"), "x");
});

test("a flag recycler cannot take falls back to the system rm", () => {
	const r = recorder();
	const target = join(r.dir, "gone");
	writeFileSync(target, "x");
	const res = run(["--one-file-system", target], `${r.dir}:/usr/bin:/bin`);
	assert.equal(res.status, 0, res.stderr);
	assert.throws(() => readFileSync(target));
	assert.throws(() => readFileSync(r.log), "recycler was not called");
});
