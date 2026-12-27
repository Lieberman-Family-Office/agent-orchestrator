// @vitest-environment node
import { describe, expect, it, vi } from "vitest";
import { createDesktopQuitController, hideWindowsForQuit, type HideableWindow } from "./desktop-quit";

import { readFileSync } from "node:fs";
import { mkdtemp, writeFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { createLaunchQuitReceipt, previousQuit, quitPreview } from "./quit-evidence";

describe("launch quit receipt", () => {
	it.each(["window first", "daemon first"])("presents once with %s", async (order) => {
		let ready = false;
		let finish!: (detail: string) => void;
		const read = vi.fn(() => new Promise<string>((resolve) => { finish = resolve; }));
		const show = vi.fn();
		const receipt = createLaunchQuitReceipt(() => ready, () => false);
		if (order === "window first") receipt.windowInitialized(read, show);
		else {
			ready = true;
			receipt.daemonStatusChanged();
		}
		expect(read).not.toHaveBeenCalled();
		ready = true;
		const pending = order === "window first" ? receipt.daemonStatusChanged() : receipt.windowInitialized(read, show);
		receipt.daemonStatusChanged();
		expect(read).toHaveBeenCalledOnce();
		expect(show).not.toHaveBeenCalled();
		finish("worker: Unknown");
		await pending;
		await receipt.daemonStatusChanged();
		expect(show).toHaveBeenCalledExactlyOnceWith("worker: Unknown");
	});

	it("suppresses readback during quit and presentation if quit begins during the read", async () => {
		let quitting = true;
		const read = vi.fn(async () => { quitting = true; return "worker: Stopped"; });
		const show = vi.fn();
		const receipt = createLaunchQuitReceipt(() => true, () => quitting);
		await receipt.windowInitialized(read, show);
		expect(read).not.toHaveBeenCalled();
		quitting = false;
		await receipt.daemonStatusChanged();
		expect(read).toHaveBeenCalledOnce();
		expect(show).not.toHaveBeenCalled();
	});
});

// Break caught: with no parent window, macOS ran the notice synchronously and
// the main process stopped until someone clicked OK. Attached to a window that
// was still hidden, it showed that window blank.
it("attaches the launch notice to the main window once it is shown", () => {
	const main = readFileSync(path.join(process.cwd(), "src/main.ts"), "utf8");
	expect(main).toMatch(/previousQuit\(desktopDataDir, initialUiSettings\.locale\),\s*\(detail\) => showMessage\(/);
	expect(main).toMatch(/const showMessage = [\s\S]*?!parent\.isVisible\(\)\) await [^;]*parent\.once\("show"[^;]*;\s*return parent && !parent\.isDestroyed\(\) \? dialog\.showMessageBox\(parent, options\)/);
});

it("previews only local nonterminated sessions; missing evidence is not zero", () => {
	expect(quitPreview({sessions:[{id:"worker-b",isTerminated:false},{id:"archived",isTerminated:true}]}, "en")).toBe("worker-b");
	expect(quitPreview({sessions:[]}, "en")).toBe("None");
	expect(quitPreview({sessions:[{id:"older"}]}, "en")).toBe("Unavailable");
});

it("reads the previous attempt without replay and preserves uncertain outcomes", async () => {
	const dir = await mkdtemp(path.join(os.tmpdir(), "ao-r5-"));
	try {
		expect(await previousQuit(dir,"en")).toBeNull();
		await writeFile(path.join(dir,"last-shutdown.json"), JSON.stringify({attemptId:"fixture",mode:"full_quit",startedAt:"2026-12-04T12:00:00Z",inventoryKnown:true,resources:[{id:"worker",kind:"agent",status:"confirmed_stopped"},{id:"timeout",kind:"shell",status:"unverified"}]}));
		const detail = await previousQuit(dir,"en");
		expect(detail).toContain("Interrupted");
		expect(detail).toContain("worker: Stopped");
		expect(detail).toContain("timeout: Unknown");
		expect(await previousQuit(dir,"en")).toBe(detail);
	} finally {await rm(dir,{recursive:true,force:true});}
});

type QuitOptions = Parameters<typeof createDesktopQuitController>[0];

function setup(overrides: Partial<QuitOptions> = {}) {
	const options: QuitOptions = {
		platform: "darwin",
		hasTray: () => true,
		preserveAgents: () => false,
		confirmAgentQuit: vi.fn(async () => true),
		quitCanceled: vi.fn(),
		hasWindow: () => true,
		closeWindow: vi.fn(),
		hideDock: vi.fn(),
		quit: vi.fn(),
		...overrides,
	};
	return { options, controller: createDesktopQuitController(options), event: { preventDefault: vi.fn() } };
}

describe("desktop quit", () => {
	it("reports a quit hidden to the tray once the window is gone, or cancelled by the draft guard", () => {
		const hidden = vi.fn();
		const hideCanceled = vi.fn();
		const { controller, event } = setup({ hidden, hideCanceled });
		controller.handleBeforeQuit(event);
		controller.windowCloseCanceled();
		expect(hideCanceled).toHaveBeenCalledOnce();
		expect(hidden).not.toHaveBeenCalled();
		controller.handleBeforeQuit(event);
		controller.windowClosed();
		expect(hidden).toHaveBeenCalledOnce();
		// A close the quit did not start reports nothing.
		controller.windowCloseCanceled();
		expect(hideCanceled).toHaveBeenCalledOnce();
	});

	it("reports hidden at once when there is no window to close", () => {
		const hidden = vi.fn();
		const { controller, event } = setup({ hasWindow: () => false, hidden });
		controller.handleBeforeQuit(event);
		expect(hidden).toHaveBeenCalledOnce();
	});

	it("closes the macOS window without quitting the tray or daemon owner", () => {
		const { options, controller, event } = setup();
		expect(controller.handleBeforeQuit(event)).toBe(true);
		expect(event.preventDefault).toHaveBeenCalledOnce();
		expect(options.closeWindow).toHaveBeenCalledOnce();
		expect(options.quit).not.toHaveBeenCalled();
	});

	it("leaves the Dock once the quit-closed window is gone", () => {
		const { options, controller, event } = setup();
		controller.handleBeforeQuit(event);
		expect(options.hideDock).not.toHaveBeenCalled();
		controller.windowClosed();
		expect(options.hideDock).toHaveBeenCalledOnce();
	});

	it("keeps the Dock icon when the draft guard cancels the close", () => {
		const { options, controller, event } = setup();
		controller.handleBeforeQuit(event);
		controller.windowCloseCanceled();
		controller.windowClosed();
		expect(options.hideDock).not.toHaveBeenCalled();
	});

	it("keeps the Dock icon when the window is closed without quitting", () => {
		const { options, controller } = setup();
		controller.windowClosed();
		expect(options.hideDock).not.toHaveBeenCalled();
	});

	it("leaves the Dock right away when quitting with no window, without exiting", () => {
		const { options, controller, event } = setup({ hasWindow: () => false });
		expect(controller.handleBeforeQuit(event)).toBe(true);
		expect(event.preventDefault).toHaveBeenCalledOnce();
		expect(options.hideDock).toHaveBeenCalledOnce();
		expect(options.closeWindow).not.toHaveBeenCalled();
		expect(options.quit).not.toHaveBeenCalled();
	});

	it.each([
		["darwin", true], ["darwin", false], ["win32", false], ["linux", false],
	] as const)("previews full quit once on %s (tray=%s) before cleanup", async (platform, tray) => {
		const { options, controller, event } = setup({ platform, hasTray: () => tray });
		if (tray) controller.quitCompletely();
		expect(controller.handleBeforeQuit(event)).toBe(true);
		expect(controller.handleBeforeQuit(event)).toBe(true);
		expect(event.preventDefault).toHaveBeenCalledTimes(2);
		expect(options.confirmAgentQuit).toHaveBeenCalledOnce();
		await vi.waitFor(() => expect(options.quit).toHaveBeenCalledTimes(tray ? 2 : 1));
		expect(controller.handleBeforeQuit(event)).toBe(false);
		expect(controller.handleBeforeQuit(event)).toBe(false);
		expect(options.closeWindow).not.toHaveBeenCalled();
		controller.cancelQuit(); // A subsequent draft warning can still veto the full quit.
		expect(controller.handleBeforeQuit(event)).toBe(true);
		if (tray) expect(options.closeWindow).toHaveBeenCalledOnce();
		else expect(options.confirmAgentQuit).toHaveBeenCalledTimes(2);
	});

	it("restores the last-window close path when the preview is canceled", async () => {
		const { controller, options, event } = setup({ platform: "linux", hasWindow: () => false, confirmAgentQuit: async () => false });
		expect(controller.handleBeforeQuit(event)).toBe(true);
		await vi.waitFor(() => expect(options.quitCanceled).toHaveBeenCalledOnce());
		expect(options.quit).not.toHaveBeenCalled();
	});

	it("ignores a stale preview answer after an updater takes over", async () => {
		let restarting = false;
		let answer!: (value: boolean) => void;
		const { options, controller, event } = setup({ platform: "win32", preserveAgents: () => restarting,
			confirmAgentQuit: () => new Promise<boolean>((resolve) => { answer = resolve; }),
		});
		expect(controller.handleBeforeQuit(event)).toBe(true);
		restarting = true;
		expect(controller.handleBeforeQuit(event)).toBe(false);
		restarting = false;
		answer(true);
		await new Promise<void>((resolve) => setImmediate(resolve));
		expect(options.quit).not.toHaveBeenCalled();
		expect(controller.handleBeforeQuit(event)).toBe(true);
	});

	it("skips the preview during an update restart, then backgrounds on ordinary macOS quit", () => {
		let restarting = true;
		const { options, controller, event } = setup({ preserveAgents: () => restarting });
		expect(controller.handleBeforeQuit(event)).toBe(false);
		restarting = false;
		expect(controller.handleBeforeQuit(event)).toBe(true);
		expect(options.closeWindow).toHaveBeenCalledOnce();
		expect(options.confirmAgentQuit).not.toHaveBeenCalled();
	});
});

describe("hideWindowsForQuit", () => {
	function makeWindow(overrides: Partial<HideableWindow> = {}): HideableWindow {
		return {
			isDestroyed: () => false,
			isVisible: () => true,
			hide: vi.fn(),
			...overrides,
		};
	}

	it("hides every visible non-destroyed window", () => {
		const main = makeWindow();
		const viewer = makeWindow();
		hideWindowsForQuit([main, viewer]);
		expect(main.hide).toHaveBeenCalledOnce();
		expect(viewer.hide).toHaveBeenCalledOnce();
	});

	it("skips already-hidden and destroyed windows", () => {
		const hidden = makeWindow({ isVisible: () => false });
		const destroyed = makeWindow({ isDestroyed: () => true });
		hideWindowsForQuit([hidden, destroyed]);
		expect(hidden.hide).not.toHaveBeenCalled();
		expect(destroyed.hide).not.toHaveBeenCalled();
	});
});
