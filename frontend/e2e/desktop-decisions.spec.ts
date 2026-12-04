import { _electron, expect, test } from "@playwright/test";
import { writeFile } from "node:fs/promises";
import { installFakeAgent } from "./support/fake-bridge";

// Opt-in Electron renderer lab. The fixture substitutes daemon reads, not DOM controls.
test("desktop decisions span two disposable projects", async ({ baseURL }, info) => {
	test.skip(process.env.AO_ELECTRON_DECISION_LAB !== "1", "Requires an isolated Electron desktop lab");
	test.setTimeout(90_000);
	const main = info.outputPath("lab.cjs");
	await writeFile(main, "const {app,BrowserWindow}=require('electron'); app.whenReady().then(()=>{globalThis.win=new BrowserWindow({show:false});win.loadURL('about:blank')});");
	const app = await _electron.launch({ args: ["--disable-background-networking", `--user-data-dir=${info.outputPath("profile")}`, main], timeout: 25_000 });
	try {
		const page = await app.firstWindow();
		page.on("pageerror", (error) => console.error("Electron renderer:", error.message));
		await installFakeAgent(page, { platform: "Linux x86_64", projectId: "alpha", projectName: "Alpha", workers: [{ id: "a", title: "Worker A", mode: "chat" }] });
		await page.route("**/*", async (route) => {
			const url = new URL(route.request().url());
			if (url.origin === new URL(baseURL!).origin) return route.continue();
			if (url.hostname !== "127.0.0.1") return route.abort();
			if (url.pathname.endsWith("/conversation")) {
				const id = url.pathname.split("/").at(-2)!;
				return route.fulfill({ json: { conversationId: `chat-${id}`, sessionId: id, controller: "busy", mode: "chat", latestSequence: 1, oldestSequence: 1, hasMoreBefore: false,
					turns: [{ id: "turn", state: "running" }], messages: [], activities: [{ id: "ask", requestId: "ask", turnId: "turn", sequence: 1, activityKind: "user_input", status: "pending",
						summary: `Question ${id}`, detail: { schema: { properties: { answer: { type: "string", title: "Answer" } } } } }] } });
			}
			if (url.pathname.endsWith("/notifications")) return route.fulfill({ json: { notifications: [], unreadCount: 0, unresolvedCount: 0 } });
			return route.fulfill({ status: 404, json: { error: { code: "FIXTURE_UNAVAILABLE", message: "Not provided by the lab" } } });
		});
		await page.goto(`${baseURL}/#/projects/alpha`);
		await page.evaluate(() => {
			const agent = window.__aoFakeAgent!;
			const original = agent.snapshot;
			agent.snapshot = () => {
				const list = original() as { sessions: { id: string }[] }[];
				return [...list, { ...list[0], id: "beta", name: "Beta", sessions: [{ ...list[0].sessions.find((s) => s.id === "a"), id: "b", workspaceId: "beta", workspaceName: "Beta" }] }];
			};
			agent.setStatus("a", "needs_input");
		});
		await page.getByRole("button", { name: /notifications/i }).first().click();
		await page.getByRole("button", { name: "Decisions" }).click();
		await expect(page.getByRole("button", { name: /Question a.*Alpha/i })).toBeVisible();
		const target = page.getByRole("button", { name: /Question b.*Beta/i });
		await target.focus();
		await target.press("Enter");
		await expect(page.getByRole("textbox", { name: /Answer/i })).toBeFocused();
	} catch (error) {
		const page = await app.firstWindow();
		console.error("Lab page:", page.url(), await page.locator("body").innerText());
		throw error;
	} finally { await app.close(); }
});
