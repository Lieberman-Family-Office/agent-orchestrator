import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { conversationQueryOptions, remoteConversationRefreshErrorKey, useConversationCommands } from "../hooks/useConversation";
import { sessionScmSummaryQueryOptions } from "../hooks/useSessionScmSummary";
import { formatTimeCompact } from "../lib/format-time";
import { LOCAL_HOST } from "../lib/hosts";
import { prCanMerge, prHasNoChecks } from "../lib/pr-display";
import { activeTurn, latestPendingInteraction, type ConversationActivity } from "../types/conversation";
import type { WorkspaceSummary, WorkspaceSession } from "../types/workspace";
import { ApprovalCard } from "./chat/ChatTimelineItems";
import { ElicitationDock } from "./chat/ElicitationDock";
import { PRActionButton } from "./PRActions";

// Detail observers share the session views' query keys and existing CDC transport.
// A row opens the existing action, never submits it. Re-read before exposing a control.
function DecisionRow({ label, context, at, ready, refresh, children }: {
	label: string; context: string; at?: string; ready: boolean; refresh: () => Promise<unknown>; children: ReactNode;
}) {
	const [open, setOpen] = useState(false);
	const target = useRef<HTMLDivElement>(null);
	useEffect(() => {
		if (!open || !ready) return;
		const node = target.current;
		(node?.querySelector<HTMLElement>('input:not(:disabled), textarea:not(:disabled), [role="group"][tabindex], button:not(:disabled)') ?? node)?.focus();
	}, [open, ready]);
	return <div className="border-b border-border py-2">
		<button className="w-full rounded px-2 py-1 text-left focus-visible:outline disabled:opacity-60" type="button" disabled={!ready} aria-expanded={open && ready}
			onClick={async () => { if (open) setOpen(false); else { try { await refresh(); setOpen(true); } catch { setOpen(false); } } }}>
			<span className="block text-control font-medium">{label}</span>
			<span className="text-caption text-muted-foreground">{context} · {at && Number.isFinite(Date.parse(at)) ? formatTimeCompact(at) : "Age unknown"}{!ready && " · Unavailable"}</span>
		</button>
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
	const query = useInfiniteQuery({ ...conversationQueryOptions(session.id, workspace.hostId), enabled: ready, refetchOnMount: "always" });
	const refreshError = useQuery({ queryKey: remoteConversationRefreshErrorKey(session.id, workspace.hostId ?? ""), enabled: false, queryFn: async () => false }).data;
	const snapshot = query.data?.pages[0];
	const matches = snapshot?.sessionId === session.id && snapshot.mode === "chat";
	const current = ready && query.isSuccess && query.fetchStatus === "idle" && !query.isStale && !refreshError && matches;
	const turn = matches ? activeTurn(snapshot, { controllerStopped: snapshot.controller.state === "stopped" }) : undefined;
	return <>{!current && <p className="text-caption text-muted-foreground">{context}: chat decisions unavailable</p>}
		{matches && (["approval", "user_input"] as const).map((kind) => {
			const item = latestPendingInteraction(snapshot.items, kind, turn);
			if (!item) return null;
			const actionable = !!item.requestId && (kind !== "approval" || !!item.decisions?.length);
			return <DecisionRow key={JSON.stringify([kind, item.requestId, item.id])} context={context} at={item.createdAt}
				label={`${kind === "approval" ? "Approval" : "Question"}: ${item.detail?.reason || item.detail?.message || item.summary}`}
				ready={current && actionable} refresh={() => query.refetch({ throwOnError: true })}>
				<ChatAction activity={item} session={session} hostId={workspace.hostId} />
			</DecisionRow>;
		})}</>;
}

function MergeRows({ workspace, session, context, ready }: Source) {
	const query = useQuery({ ...sessionScmSummaryQueryOptions(session.id, workspace.hostId), enabled: ready, refetchInterval: false, refetchOnMount: "always" });
	const current = ready && query.isSuccess && query.fetchStatus === "idle";
	return <>{!current && <p className="text-caption text-muted-foreground">{context}: merge decisions unavailable</p>}
		{query.data?.prs.map((pr) => {
			if (!pr.url || !pr.ci || !pr.review || !pr.mergeability || typeof pr.review.hasUnresolvedHumanComments !== "boolean") {
				return <p key={pr.url ?? pr.number}>{context}: PR #{pr.number} evidence unavailable</p>;
			}
			const noChecks = Array.isArray(pr.ci.failingChecks) && Array.isArray(pr.ci.checks) && prHasNoChecks(pr);
			if (!prCanMerge(pr, { noChecks })) return null;
			return <DecisionRow key={JSON.stringify([pr.url, pr.headSha])} context={context} label={`Manual merge: #${pr.number} ${pr.title}`} at={pr.updatedAt}
				ready={current && !!pr.headSha} refresh={() => query.refetch({ throwOnError: true })}>
				<PRActionButton sessionId={session.id} hostId={workspace.hostId} pr={pr} canMerge pollStack={false} />
			</DecisionRow>;
		})}</>;
}

export function DecisionQueue({ workspaces, localReady, remoteReady, remoteUnavailable, hosts }: {
	workspaces: WorkspaceSummary[]; localReady: boolean; remoteReady: Set<string>; remoteUnavailable: string[]; hosts: { hostId: string; label: string }[];
}) {
	const hostLabel = (id: string) => hosts.find((host) => host.hostId === id)?.label ?? id;
	return <section aria-label="Current decisions" className="min-h-0 overflow-y-auto px-3 py-2">
		<h3 className="text-control font-medium">Current decisions</h3>
		<div className="empty:after:content-['No_current_decisions']">
			{!localReady && <p>Local decisions unavailable</p>}
			{remoteUnavailable.map((id) => <p key={id}>{hostLabel(id)}: decisions unavailable</p>)}
			{workspaces.map((workspace) => workspace.kind === "cloud" ? <p key={JSON.stringify(["cloud", workspace.cloudOrgId, workspace.id])}>{workspace.name}: cloud decisions unavailable</p> :
				workspace.sessions.map((session) => {
					if (session.isTerminated || session.status === "terminated") return null;
					const host = workspace.hostId ?? LOCAL_HOST;
					const context = `${host === LOCAL_HOST ? "Local" : hostLabel(host)} · ${workspace.name} · ${session.title}`;
					const ready = (workspace.hostId ? remoteReady.has(host) : localReady) && session.statusReadiness !== "checking" && session.statusReadiness !== "unavailable";
					const source = { session, workspace, ready, context };
					return <SessionRows key={JSON.stringify([host, workspace.id, session.id])} {...source} />;
				}))}
		</div>
	</section>;
}

function SessionRows(source: Source) {
	return <>{source.session.mode === "chat" && <ChatRows {...source} />}
		{source.session.prs?.some((pr) => pr.state === "open") && <MergeRows {...source} />}</>;
}
