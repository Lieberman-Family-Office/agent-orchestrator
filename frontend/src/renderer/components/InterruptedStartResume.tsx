import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { useQueryClient } from "@tanstack/react-query";
import { apiClient, apiErrorCode } from "../lib/api-client";
import { workspaceQueryKeyForHost } from "../hooks/useWorkspaceQuery";
import type { WorkspaceSession } from "../types/workspace";
import { Button } from "./ui/button";
import { Checkbox } from "./ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogTitle, DialogTrigger } from "./ui/dialog";

type ResultKey = `board.resume${"Changed" | "Writer" | "Setup" | "Busy" | "Done" | "Already" | "Unconfirmed" | "NotAttempted"}`;
const reasons: Partial<Record<string, ResultKey>> = {
	INTERRUPTED_START_CHANGED: "board.resumeChanged",
	SESSION_INCOMPLETE_HANDLE: "board.resumeWriter",
	INTERRUPTED_SETUP: "board.resumeSetup",
	INTERFACE_TRANSITION_IN_PROGRESS: "board.resumeBusy",
	SESSION_OPERATION_IN_PROGRESS: "board.resumeBusy",
	AGENT_RESUME_IN_PROGRESS: "board.resumeBusy",
};

export function InterruptedStartResume({ sessions }: { sessions: WorkspaceSession[] }) {
	const { t } = useTranslation();
	const query = useQueryClient();
	const [rows, setRows] = useState<WorkspaceSession[] | null>(null);
	const [selected, setSelected] = useState<string[]>([]);
	const [results, setResults] = useState<Record<string, ResultKey>>({});
	const [busy, setBusy] = useState(false);
	const active = useRef(false);
	useEffect(() => { active.current = true; return () => { active.current = false; }; }, []);
	const candidates = sessions.filter(s => !s.cloud && !s.isTerminated && s.kind === "worker" && s.mode === "chat" && s.provisionState === "failed" && s.createdAt && Number.isSafeInteger(s.interruptedStartRevision));
	if (!rows && !candidates.length) return null;
	async function resume() {
		if (!rows || busy || !selected.length) return;
		setBusy(true);
		let uncertain = false;
		for (const row of rows.filter(s => selected.includes(s.id))) {
			if (!active.current) break;
			let key: ResultKey = uncertain ? "board.resumeNotAttempted" : "board.resumeUnconfirmed";
			if (!uncertain) {
				try {
					const { data, error } = await apiClient.POST("/api/v1/sessions/{sessionId}/resume-interrupted", { params: { path: { sessionId: row.id } }, body: { projectId: row.workspaceId, createdAt: row.createdAt!, expectedRevision: row.interruptedStartRevision! } });
					if (error) key = reasons[apiErrorCode(error) ?? ""] ?? key;
					else if (data?.sessionId === row.id && data.outcome === "resumed") key = "board.resumeDone";
					else if (data?.sessionId === row.id && data.outcome === "already_resumed") key = "board.resumeAlready";
				} catch { /* The daemon may still own this start. Do not send the next one. */ }
				uncertain = key === "board.resumeUnconfirmed";
			}
			if (active.current) setResults(previous => ({ ...previous, [row.id]: key }));
		}
		void query.invalidateQueries({ queryKey: workspaceQueryKeyForHost() });
		if (active.current) setBusy(false);
	}
	return <Dialog open={rows !== null} onOpenChange={open => {
		if (busy) return;
		setRows(open ? candidates : null); setSelected([]); setResults({});
	}}>
		<DialogTrigger asChild><Button variant="ghost" size="sm">{t("board.resumeInterrupted")}</Button></DialogTrigger>
		<DialogContent showCloseButton={!busy}>
			<DialogTitle>{t("board.resumeInterrupted")}</DialogTitle>
			<DialogDescription>{t("board.resumeDescription")}</DialogDescription>
			<ul className="max-h-72 overflow-y-auto" aria-live="polite">{rows?.map(row => <li key={row.id} className="flex items-center justify-between gap-2 py-1">
				<label className="flex items-center gap-2"><Checkbox checked={selected.includes(row.id)} disabled={busy || Object.keys(results).length > 0} onCheckedChange={checked => setSelected(ids => checked === true ? [...ids, row.id] : ids.filter(id => id !== row.id))} />{row.title}</label>
				{results[row.id] && <span className="text-sm text-muted-foreground">{t(results[row.id])}</span>}
			</li>)}</ul>
			<Button disabled={busy || !selected.length || Object.keys(results).length > 0} onClick={() => void resume()}>{t("board.resumeSelected")}</Button>
		</DialogContent>
	</Dialog>;
}
