import { describe, expect, it, vi } from "vitest";
import { createDesktopQuitController, hideWindowsForQuit, type HideableWindow } from "./desktop-quit";

import { mkdtemp, writeFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { previousQuit, quitPreview } from "./quit-evidence";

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
		isUpdateRestartRequested: () => false,
		hasWindow: () => true,
		closeWindow: vi.fn(),
		hideDock: vi.fn(),
		quit: vi.fn(),
		...overrides,
	};
	return { options, controller: createDesktopQuitController(options), event: { preventDefault: vi.fn() } };
}

describe("desktop quit", () => {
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

	it("waits for an explicit full-quit preview and respects cancellation", async () => {
		const { controller, options } = setup();
		const confirm = vi.fn(async () => false);
		await controller.previewQuit(confirm);
		expect(options.quit).not.toHaveBeenCalled();
		expect(confirm).toHaveBeenCalledOnce();
	});

	it("allows explicit full quit and its cleanup continuation", () => {
		const { options, controller, event } = setup();
		controller.quitCompletely();
		expect(options.quit).toHaveBeenCalledOnce();
		expect(controller.handleBeforeQuit(event)).toBe(false);
		expect(controller.handleBeforeQuit(event)).toBe(false);
		expect(event.preventDefault).not.toHaveBeenCalled();
		expect(options.closeWindow).not.toHaveBeenCalled();
	});

	it("restores ordinary background quit after a full-quit draft warning is canceled", () => {
		const { options, controller, event } = setup();
		controller.quitCompletely();
		controller.cancelQuit();
		expect(controller.handleBeforeQuit(event)).toBe(true);
		expect(options.closeWindow).toHaveBeenCalledOnce();
	});

	it("allows update restart, then backgrounds again if the update is canceled", () => {
		let restarting = true;
		const { controller, event } = setup({ isUpdateRestartRequested: () => restarting });
		expect(controller.handleBeforeQuit(event)).toBe(false);
		restarting = false;
		expect(controller.handleBeforeQuit(event)).toBe(true);
	});

	it.each<NodeJS.Platform>(["win32", "linux"])("keeps %s quit behavior unchanged", (platform) => {
		const { controller, event } = setup({ platform });
		expect(controller.handleBeforeQuit(event)).toBe(false);
		expect(event.preventDefault).not.toHaveBeenCalled();
	});

	it("really exits if the tray could not be created, including early startup", () => {
		const { controller, event } = setup({ hasTray: () => false });
		expect(controller.handleBeforeQuit(event)).toBe(false);
		expect(event.preventDefault).not.toHaveBeenCalled();
	});

	it("does not intercept a full-quit cleanup continuation after background eligibility is revoked", () => {
		let canBackground = true;
		const { controller, event } = setup({ hasTray: () => canBackground });
		canBackground = false;
		expect(controller.handleBeforeQuit(event)).toBe(false);
		expect(event.preventDefault).not.toHaveBeenCalled();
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
