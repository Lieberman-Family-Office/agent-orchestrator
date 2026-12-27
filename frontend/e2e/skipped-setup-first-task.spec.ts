import { _electron, expect, test } from "@playwright/test";
import { writeFile } from "node:fs/promises";
import path from "node:path";
import { installFakeBridge } from "./support/fake-bridge";

// TestSkippedSetupFirstTask supplies an isolated daemon and inspects the ACP receipt.
test("desktop: a confirmed setup skip leads to one explicit first task", async ({ baseURL, request }) => {
	const port = Number(process.env.AO_FIRST_TASK_DAEMON_PORT);
	test.skip(!port, "Run through the desktopboundary Go harness");
	test.setTimeout(120_000);
	const api = `http://127.0.0.1:${port}/api/v1`;
	const app = await _electron.launch({ executablePath: process.env.AO_E2E_ELECTRON_PATH, args: [path.join(__dirname, "support/electron-shell.cjs")] });
	try {
		const page = await app.firstWindow();
		await installFakeBridge(page, { daemonPort: port, firstRun: true });
		await page.addInitScript(() => {
			if (!localStorage.getItem("fixture.firstRunSeen")) localStorage.setItem("ao.firstRun.step", "tools");
		});
		// Other harnesses on the CI image are outside this single-provider fixture.
		// Keep the real daemon's observations for Claude, including their freshness.
		await page.route(`${api}/agents/readiness**`, async (route) => {
			const response = await route.fetch();
			if (!response.ok()) return route.fulfill({ response });
			const { agents } = await response.json();
			const selected = agents.filter((agent: { id: string }) => agent.id === "claude-code");
			await route.fulfill({ response, json: { agents: selected } });
		});
		async function checkReadiness(expected: "not_ready" | "ready") {
			// External sign-in changes the CLI identity. Refresh the default account used by delegation.
			const accounts = await request.get(`${api}/agents/accounts?refresh=true`);
			expect(accounts.ok()).toBe(true);
			expect((await accounts.json()).accounts).toContainEqual(expect.objectContaining({
				provider: "claude", device: true, default: true, loggedIn: expected === "ready",
			}));
			expect((await request.post(`${api}/agents/claude-code/probe`)).ok()).toBe(true);
			const response = await request.get(`${api}/agents/readiness`);
			expect(response.ok()).toBe(true);
			expect((await response.json()).agents).toContainEqual(expect.objectContaining({ id: "claude-code", effectiveReadiness: expected }));
		}
		await checkReadiness("not_ready");
		let delegates = 0;
		page.on("request", (r) => { if (r.method() === "POST" && r.url() === `${api}/orchestrators/delegate`) delegates++; });
		await page.goto(`${baseURL}/#/`);
		await page.getByRole("button", { name: "Skip setup", exact: true }).click();
		await page.getByRole("dialog", { name: "Skip setup?" }).getByRole("button", { name: "Skip setup", exact: true }).click();
		await expect(page.getByRole("link", { name: "Finish agent setup" })).toBeVisible();
		expect(await page.evaluate(() => localStorage.getItem("ao.firstRun.agentSetupSkipped"))).toBe("true");
		await page.reload();
		await page.getByRole("link", { name: "Finish agent setup" }).click();
		await expect(page.getByRole("textbox", { name: "Search agents" })).toBeVisible();
		// Complete sign-in at the synthetic provider; the real daemon must verify it.
		await writeFile(process.env.AO_FIRST_TASK_SIGN_IN!, "ready");
		await checkReadiness("ready");
		await page.keyboard.press("Escape");
		await page.reload();
		await expect(page.getByRole("combobox", { name: "Message the agent" })).toBeVisible({ timeout: 15_000 });
		await expect.poll(() => page.evaluate(() => localStorage.getItem("ao.firstRun.agentSetupSkipped"))).toBeNull();
		const projects = await request.post(`${api}/projects`, { data: { path: process.env.AO_FIRST_TASK_REPO! } });
		expect(projects.status()).toBe(201);
		const { project } = await projects.json();
		const configured = await request.put(`${api}/projects/${project.id}/config`, { data: { config: {
			worker: { agent: "claude-code" }, agentConfig: { permissions: "default" },
		} } });
		expect(configured.ok()).toBe(true);
		await page.goto(`${baseURL}/#/new?project=${project.id}`);
		const prompt = page.getByRole("combobox", { name: "Message the agent" });
		await prompt.fill(process.env.AO_FIRST_TASK_BRIEF!);
		const sessions = await request.get(`${api}/sessions`);
		expect(sessions.ok()).toBe(true);
		expect((await sessions.json()).sessions ?? []).toHaveLength(0);
		expect(delegates).toBe(0);
		const delivery = page.waitForResponse((r) => r.url() === `${api}/orchestrators/delegate` && r.request().method() === "POST");
		await prompt.press("Enter");
		const response = await delivery;
		expect(response.ok(), await response.text()).toBe(true);
		const { workerId } = await response.json();
		expect(workerId).toBeTruthy();
		await expect(page).toHaveURL(new RegExp(`/sessions/${workerId}(?:[?]|$)`), { timeout: 15_000 });
		expect(delegates).toBe(1);
	} finally {
		await app.close();
	}
});
