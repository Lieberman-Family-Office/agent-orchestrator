import { readFile } from "node:fs/promises";
import path from "node:path";
import { trayCatalogs, type TrayMessageKey } from "./tray-catalog.generated";
import type { AppLocale } from "../shared/ui-locale";

function record(value: unknown): value is Record<string, unknown> {
	return value !== null && typeof value === "object";
}

export function quitPreview(body: unknown, locale: AppLocale): string {
	const t = trayCatalogs[locale];
	if (!record(body) || !Array.isArray(body.sessions) || body.nextCursor) return t["device.statusUnavailable"];
	const ids: string[] = [];
	for (const row of body.sessions) {
		if (!record(row) || typeof row.id !== "string" || !row.id || typeof row.isTerminated !== "boolean") return t["device.statusUnavailable"];
		if (!row.isTerminated) ids.push(row.id);
	}
	return ids.sort().join("\n") || t["pr.review.none"];
}

export function createLaunchQuitReceipt(isReady: () => boolean, isQuitting: () => boolean) {
	let consumed = false;
	let present: (() => Promise<void>) | undefined;
	function daemonStatusChanged() {
		if (!present || consumed || !isReady() || isQuitting()) return;
		// The ready daemon holds the data lock. Claim this launch's read before any await.
		consumed = true;
		return present().catch(() => undefined);
	}
	return {
		daemonStatusChanged,
		windowInitialized(read: () => Promise<string | null>, show: (detail: string) => Promise<unknown>) {
			present = async () => {
				const detail = await read();
				if (detail && !isQuitting()) await show(detail);
			};
			return daemonStatusChanged();
		},
	};
}

export async function previousQuit(dataDir: string, locale: AppLocale): Promise<string | null> {
	const t = trayCatalogs[locale];
	try {
		const r: unknown = JSON.parse(await readFile(path.join(dataDir, "last-shutdown.json"), "utf8"));
		if (!record(r) || typeof r.attemptId !== "string" || typeof r.startedAt !== "string" || !Array.isArray(r.resources)) return t["device.statusUnavailable"];
		const mode = r.mode === "replacement" ? t["tray.replacement"] : r.mode === "full_quit" ? t["tray.quit"] : t["activity.unknown"];
		const lines = [mode, `${r.startedAt} · ${r.attemptId}`];
		if (typeof r.finishedAt !== "string") lines.push(t["browser.downloads.interrupted"]);
		if (r.inventoryKnown !== true) lines.push(t["device.statusUnavailable"]);
		const labels: Record<string, TrayMessageKey> = { confirmed_stopped: "scriptRun.stepStatus.stopped", failed: "scriptRun.stepStatus.failed", preserved: "tray.preserved" };
		for (const row of r.resources) {
			if (!record(row) || typeof row.id !== "string" || typeof row.kind !== "string") { lines.push(t["activity.unknown"]); continue; }
			const state = typeof row.status === "string" && Object.prototype.hasOwnProperty.call(labels, row.status) ? labels[row.status] : "activity.unknown";
			const kinds: Record<string, TrayMessageKey> = { agent:"inspector.agent", shell:"workbench.terminal", shells:"workbench.terminal", reviewer:"terminal.reviewer", reviewer_pane:"terminal.reviewer", "provider:session":"settings.cloudProvider.label", "provider:review":"terminal.reviewer", side:"settings.cloudProvider.label" };
			const kind = Object.prototype.hasOwnProperty.call(kinds, row.kind) ? t[kinds[row.kind]] : t["activity.unknown"];
			lines.push(`${kind} · ${row.id}: ${t[state]}`);
		}
		return lines.join("\n");
	} catch (error) { return (error as NodeJS.ErrnoException).code === "ENOENT" ? null : t["device.statusUnavailable"]; }
}
