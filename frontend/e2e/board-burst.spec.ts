import { expect, test } from "@playwright/test";
import { spawn, execFileSync } from "node:child_process";
import { createInterface } from "node:readline";
import { once } from "node:events";
import { resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { installFakeBridge } from "./support/fake-bridge";

// Build the Go cdc test binary, set AO_R4_BINARY to it, then run this config
// with --repeat-each=5. Normal smoke runs must not start a benchmark child.
test("SQLite commit to board render under CDC burst", async ({ page, baseURL }, info) => {
	test.skip(!process.env.AO_R4_BINARY, "Requires the isolated Go fixture and board-burst.config.ts");
	test.setTimeout(240_000);
	const child = spawn(resolve(process.env.AO_R4_BINARY!), ["-test.run=^TestBoardBurstFixture$", "-test.timeout=4m"], {
		env: { ...process.env, AO_R4_CHILD: "1" }, stdio: ["pipe", "pipe", "inherit"],
	});
	const exited = once(child, "exit");
	const lines = createInterface({ input: child.stdout })[Symbol.asyncIterator]();
	async function read<T>(): Promise<T> {
		for (;;) {
			const line = await lines.next();
			if (line.done) throw new Error("Go fixture exited before its reply");
			if (line.value.startsWith("R4 ")) return JSON.parse(line.value.slice(3));
			console.log(line.value);
		}
	}
	const usage = (): { cpuMs: number; packageIdle: number; interrupt: number } => JSON.parse(execFileSync("python3", ["e2e/support/r4-process-usage.py", String(child.pid)], { encoding: "utf8" }));
	try {
		const { url, base, ids } = await read<{ url: string; base: number; ids: string[] }>();
		await installFakeBridge(page, { daemonPort: Number(new URL(url).port) });
		await page.route("**/*", route => {
			const origin = new URL(route.request().url()).origin;
			return origin === url || origin === baseURL ? route.continue() : route.abort();
		});
		page.on("pageerror", err => console.log("R4 renderer error:", err.message));
		page.on("console", msg => { if (msg.type() === "error" && !msg.text().includes("Failed to load resource")) console.log("R4 renderer:", msg.text().slice(0,200)); });
		await page.addInitScript(({ base, url }) => {
			const seen = { frames: 0, badOrder: 0, opened: 0, rendered: {} as Record<string, number> };
			Object.assign(window, { r4: seen });
			const Native = window.EventSource;
			window.EventSource = class extends Native {
				constructor(input: string | URL, init?: EventSourceInit) {
					super(input, init);
					if (new URL(input).href.startsWith(`${url}/api/v1/events?`)) {
						this.addEventListener("open", () => seen.opened++);
						this.addEventListener("session_updated", (e: MessageEvent) => {
							if (Number(e.lastEventId) !== base + ++seen.frames) seen.badOrder++;
						});
					}
				}
			};
		}, { base, url });
		await page.goto(`/e2e/performance/board-burst.html?port=${new URL(url).port}`);
		const source = '[data-column="building"] [data-testid="board-session-card"]';
		// No PR in this fixture: this fork shows “Needs input” in Building.
		const target = source;
		await expect(page.locator(source)).toHaveCount(101, { timeout: 30_000 });
		await page.waitForFunction(() => window.r4.opened === 1);
		// Measure the browser-to-Go monotonic clock offset. Half of the best
		// round trip bounds error; do not add unrelated stage percentiles.
		const sync = () => page.evaluate(async url => {
			let offset = 0, error = Infinity;
			for (let i=0; i<7; i++) {
				const a=performance.now(), remote=Number(await (await fetch(`${url}/clock`, { cache:"no-store" })).text()), b=performance.now();
				if ((b-a)/2 < error) { error=(b-a)/2; offset=remote-(a+b)/2; }
			}
			return { offset, error };
		}, url);
		const before = await sync();
		child.stdin.write("idle\n"); const idlePolls = await read<number>();
		const idle = usage(); const idleStart = performance.now(); await delay(3000); const active = usage();
		const idleWindowMs = performance.now() - idleStart;
		await page.evaluate(target => {
			function observe() {
				for (const card of document.querySelectorAll<HTMLElement>(target)) {
					if (card.checkVisibility() && card.innerText.includes("Needs input")) window.r4.rendered[card.dataset.sessionId!] ??= performance.now();
				}
				if (Object.keys(window.r4.rendered).length < 100) requestAnimationFrame(observe);
			}
			requestAnimationFrame(observe);
		}, target);
		child.stdin.write("commit\n"); const { commitMs, idleEnd } = await read<{ commitMs: number; idleEnd: number }>();
		await page.waitForFunction(() => window.r4.frames >= 5120 && Object.keys(window.r4.rendered).length === 100, undefined, { timeout: 20_000 }).catch(() => {});
		const end = usage();
		const result = await page.evaluate(target => ({ ...window.r4, order: Array.from(document.querySelectorAll<HTMLElement>(target)).filter(c => c.innerText.includes("Needs input")).map(c => c.dataset.sessionId) }), target);
		console.log("R4 observed", result.frames, Object.keys(result.rendered).length, result.order.length);
		const after = await sync();
		await page.close();
		child.stdin.write("finish\n"); const transport = await read<{ connections:number; resume:number; injected:number }>();
		const samples = ids.filter(id => id in result.rendered).map(id => result.rendered[id] + before.offset - commitMs).sort((a,b)=>a-b);
		const pct = (p:number) => samples[Math.ceil(p*samples.length)-1] ?? null;
		const evidence = { run:info.repeatEachIndex+1, expected:100, observed:samples.length, missed:100-samples.length, p50:pct(.5), p95:pct(.95), max:pct(1), frames:result.frames, outOfOrder:result.badOrder, finalOrder:result.order.join()===ids.toReversed().join(), ...transport, resumeOffset:transport.resume-base, clockErrorMs:Math.max(before.error,after.error)+Math.abs(before.offset-after.offset), idleWindowMs, idlePolls:idleEnd-idlePolls, idleCpuMs:active.cpuMs-idle.cpuMs, idlePackageWakeups:active.packageIdle-idle.packageIdle, idleInterruptWakeups:active.interrupt-idle.interrupt, activeCpuMs:end.cpuMs-active.cpuMs };
		console.log("R4 baseline", JSON.stringify(evidence));
		await info.attach("r4-baseline", { body:JSON.stringify({ evidence, ids, samples, ...result, before, after, commitMs }), contentType:"application/json" });
		expect(evidence).toMatchObject({ missed:0, frames:5120, outOfOrder:0, finalOrder:true, connections:2, resumeOffset:2560, injected:1 });
		expect(samples[0]).toBeGreaterThanOrEqual(-evidence.clockErrorMs);
		expect((await exited)[0]).toBe(0);
	} finally { child.stdin.end(); if (child.exitCode === null) child.kill(); }
});

declare global { interface Window { r4: { frames:number; badOrder:number; opened:number; rendered: Record<string,number> } } }
