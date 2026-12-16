import { useQuery } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { fetchPendingInteractions, useConversationCommands } from "../hooks/useConversation";
import { sessionScmSummaryQueryOptions, type SessionPRSummary } from "../hooks/useSessionScmSummary";
import { formatTimeCompact } from "../lib/format-time";
import { LOCAL_HOST } from "../lib/hosts";
import { prCanMerge, prHasNoChecks } from "../lib/pr-display";
import type { ConversationActivity } from "../types/conversation";
import type { WorkspaceSummary, WorkspaceSession } from "../types/workspace";
import { ApprovalCard } from "./chat/ChatTimelineItems";
import { ElicitationDock } from "./chat/ElicitationDock";
import { PRActionButton } from "./PRActions";
import { Pressable } from "./ui/pressable";

// Detail observers share the session views' query keys and existing CDC transport.
// A row opens the existing action, never submits it. Re-read before exposing a control.
function DecisionRow({ label, context, at, ready, refresh, children }: {
	label: string; context: string; at?: string; ready: boolean; refresh: () => Promise<unknown>; children: ReactNode;
}) {
	const { t } = useTranslation();
	const [open, setOpen] = useState(false);
	const target = useRef<HTMLDivElement>(null);
	useEffect(() => {
		if (!open || !ready) return;
		const node = target.current;
		if (!node) return;
		const focus = () => {
			const field = node.querySelector<HTMLElement>('input:not(:disabled), textarea:not(:disabled), select:not(:disabled)')
				?? node.querySelector<HTMLElement>('[data-decision-primary]:not(:disabled), button[type="submit"]:not(:disabled)');
			field?.focus();
			return !!field;
		};
		if (focus()) return;
		node.focus();
		// A cold stack lookup enables the merge button after this card has mounted.
		const observer = new MutationObserver(() => { if (document.activeElement !== node || focus()) observer.disconnect(); });
		observer.observe(node, { attributes: true, attributeFilter: ["disabled"], childList: true, subtree: true });
		return () => observer.disconnect();
	}, [open, ready]);
	return <div className="border-b border-border py-2">
		<Pressable className="w-full rounded px-2 py-1 hover:bg-interactive-hover focus-visible:outline disabled:opacity-60" disabled={!ready} aria-expanded={open && ready}
			onClick={async () => { if (open) setOpen(false); else { try { await refresh(); setOpen(true); } catch { setOpen(false); } } }}>
			<span className="block text-control font-medium">{label}</span>
			<span className="text-caption text-muted-foreground">{context} · {at && Number.isFinite(Date.parse(at)) ? formatTimeCompact(at) : t("decisions.ageUnknown")}{!ready && ` · ${t("device.statusUnavailable")}`}</span>
		</Pressable>
		{open && ready && <div ref={target} tabIndex={-1} className="p-2">{children}</div>}
	</div>;
}

function ChatAction({ activity, session, hostId }: { activity: ConversationActivity; session: WorkspaceSession; hostId?: string }) {
	const commands = useConversationCommands(session.id, hostId);
	return <>{activity.activityKind === "approval" ? <ApprovalCard activity={activity} busy={commands.busy} onDecide={commands.resolve} />
		: <ElicitationDock activity={activity} harness={session.provider} onResolve={commands.resolveInput} />}
		{commands.error && <p role="alert">{commands.error}</p>}</>;
}

type Source = { workspace: WorkspaceSummary; session: WorkspaceSession; context: string; ready: boolean };
function ChatRows({ workspace, session, context, ready }: Source) {
	const { t } = useTranslation();
	const query = useQuery({ queryKey: ["pending-interactions", workspace.hostId ?? LOCAL_HOST, session.id], enabled: ready,
		queryFn: ({ signal }) => fetchPendingInteractions(session.id, workspace.hostId, signal), retry: false, refetchOnMount: "always" });
	const current = ready && query.isSuccess && query.fetchStatus === "idle";
	return <>{!current && <p className="text-caption text-muted-foreground">{t("decisions.chatUnavailable", { source: context })}</p>}
		{query.data?.map((item) => {
			const kind = item.activityKind;
			const actionable = !!item.requestId && (kind !== "approval" || !!item.decisions?.length);
			return <DecisionRow key={JSON.stringify([kind, item.requestId, item.id])} context={context} at={item.createdAt}
				label={t(kind === "approval" ? "decisions.approval" : "decisions.question", { summary: item.detail?.reason || item.detail?.message || item.summary })}
				ready={current && actionable} refresh={() => query.refetch({ throwOnError: true })}>
				<ChatAction activity={item} session={session} hostId={workspace.hostId} />
			</DecisionRow>;
		})}</>;
}

// The daemon's open-PR refresh backstop is five minutes. Expire the display
// locally at the oldest observation's deadline; this never initiates a fetch.
const PR_EVIDENCE_MAX_AGE = 5 * 60_000;
function evidenceDeadline(pr: SessionPRSummary, now: number) {
	const times = [pr.observedAt, pr.ciObservedAt, pr.reviewObservedAt].map((at) => Date.parse(at ?? ""));
	return times.every((at) => Number.isFinite(at) && at <= now) ? Math.min(...times) + PR_EVIDENCE_MAX_AGE : 0;
}

function MergeRows({ workspace, session, context, ready }: Source) {
	const { t } = useTranslation();
	const query = useQuery({ ...sessionScmSummaryQueryOptions(session.id, workspace.hostId), enabled: ready, refetchInterval: false, refetchOnMount: "always" });
	const current = ready && query.isSuccess && query.fetchStatus === "idle";
	const [, expire] = useState(0);
	const now = Date.now();
	const nextExpiry = Math.min(...(query.data?.prs ?? []).map((pr) => evidenceDeadline(pr, now)).filter((time) => time > now));
	useEffect(() => {
		if (!Number.isFinite(nextExpiry)) return;
		const timer = setTimeout(() => expire((n) => n + 1), Math.max(0, nextExpiry - Date.now()) + 1);
		return () => clearTimeout(timer);
	}, [nextExpiry]);
	return <>{!current && <p className="text-caption text-muted-foreground">{t("decisions.mergeUnavailable", { source: context })}</p>}
		{query.data?.prs.map((pr) => {
			if (evidenceDeadline(pr, now) <= now || !pr.url || !pr.headSha || !pr.ci || !pr.review || !pr.mergeability ||
				typeof pr.review.hasUnresolvedHumanComments !== "boolean" || !Array.isArray(pr.review.unresolvedBy) ||
				!Number.isSafeInteger(pr.review.unresolvedThreadCount) || pr.review.unresolvedThreadCount! < 0) {
				return <p key={pr.url ?? pr.number}>{t("decisions.evidenceUnavailable", { source: context, number: pr.number })}</p>;
			}
			const noChecks = Array.isArray(pr.ci.failingChecks) && Array.isArray(pr.ci.checks) && prHasNoChecks(pr);
			if (pr.review.unresolvedThreadCount !== 0 || pr.review.unresolvedBy.length || !prCanMerge(pr, { noChecks })) return null;
			return <DecisionRow key={JSON.stringify([pr.url, pr.headSha])} context={context} label={t("decisions.manualMerge", { number: pr.number, title: pr.title })} at={pr.updatedAt}
				ready={current && !!pr.headSha} refresh={() => query.refetch({ throwOnError: true })}>
				<PRActionButton sessionId={session.id} hostId={workspace.hostId} pr={pr} canMerge pollStack={false} />
			</DecisionRow>;
		})}</>;
}

export function DecisionQueue({ workspaces, localReady, remoteReady, remoteUnavailable, hosts }: {
	workspaces: WorkspaceSummary[]; localReady: boolean; remoteReady: Set<string>; remoteUnavailable: string[]; hosts: { hostId: string; label: string }[];
}) {
	const { t } = useTranslation();
	const hostLabel = (id: string) => hosts.find((host) => host.hostId === id)?.label ?? id;
	return <section aria-label={t("decisions.title")} className="min-h-0 overflow-y-auto px-3 py-2">
		<h3 className="text-control font-medium">{t("decisions.title")}</h3>
		<div>
			{!localReady && <p>{t("decisions.localUnavailable")}</p>}
			{remoteUnavailable.map((id) => <p key={id}>{t("decisions.hostUnavailable", { host: hostLabel(id) })}</p>)}
			{workspaces.map((workspace) => workspace.kind === "cloud" ? <p key={JSON.stringify(["cloud", workspace.cloudOrgId, workspace.id])}>{t("decisions.cloudUnavailable", { workspace: workspace.name })}</p> :
				workspace.sessions.map((session) => {
					if (session.isTerminated || session.status === "terminated") return null;
					const host = workspace.hostId ?? LOCAL_HOST;
					const context = `${host === LOCAL_HOST ? t("createProject.kindLocal") : hostLabel(host)} · ${workspace.name} · ${session.title}`;
					const ready = (workspace.hostId ? remoteReady.has(host) : localReady) && session.statusReadiness !== "checking" && session.statusReadiness !== "unavailable";
					const source = { session, workspace, ready, context };
					return <SessionRows key={JSON.stringify([host, workspace.id, session.id])} {...source} />;
				}))}
			<p className="hidden only:block">{t("decisions.empty")}</p>
		</div>
	</section>;
}

function SessionRows(source: Source) {
	return <>{source.session.mode === "chat" && <ChatRows {...source} />}
		{source.session.prs?.some((pr) => pr.state === "open") && <MergeRows {...source} />}</>;
}
