import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { aoBridge } from "../lib/bridge";
import type { NotificationDTO, NotificationListStatus, NotificationsPage } from "../lib/notifications";
import { useNotificationPreferencesStore } from "../stores/notification-preferences-store";
import { NotificationCenter, NotificationRuntime } from "./NotificationCenter";
import { TooltipProvider } from "./ui/tooltip";

const mocks = vi.hoisted(() => ({
	clearLocal: vi.fn(),
	clearAllLocal: vi.fn(),
	clearRemote: vi.fn(),
	markLocal: vi.fn(),
	markRemote: vi.fn(),
	navigate: vi.fn(),
	clientForHost: vi.fn(),
	fetchOlder: vi.fn(),
}));

function notification(title: string): NotificationDTO {
	return {
		id: "same-notification",
		sessionId: "same-session",
		projectId: "same-project",
		prUrl: "",
		type: "needs_input",
		title,
		body: `${title} body`,
		status: "unread",
		createdAt: "2026-09-30T10:00:00Z",
		target: { kind: "session", sessionId: "same-session" },
	};
}

const local = notification("Local ping");
const hostA = notification("A ping");
const hostB = notification("B ping");
let remoteA: NotificationDTO[] = [hostA];
let remoteB: NotificationDTO[] = [hostB];
let unreadOnlyA: NotificationDTO[] = [];
let nextCursorA: string | undefined;
let unreadNextCursorA: string | undefined;
let remoteSessionsReady = true;
let remoteWorkspaceFailed = false;
let remoteTerminatedA = false;
let decisionSessions = false;
const decisionFields = () => decisionSessions ? { mode: "chat", statusReadiness: "ready", prs: [{ state: "open" }] } : {};
let remoteErrorB = false;
const page = (item: NotificationDTO): NotificationsPage => ({
	notifications: [item], unreadCount: 1, unresolvedCount: 1,
});
const remotePage = (items: NotificationDTO[]): NotificationsPage => ({
	notifications: items, unreadCount: items.length, unresolvedCount: items.length,
});
const query = (item: NotificationDTO) => ({
	data: { pageParams: [""], pages: [page(item)] },
	fetchNextPage: vi.fn(),
	hasNextPage: false,
	isError: false,
	isFetchNextPageError: false,
	isFetchingNextPage: false,
	isLoading: false,
});

// Reporting attention to daemons is covered by desktop-attention-reporter.test.ts.
vi.mock("../hooks/useDesktopAttentionReporter", () => ({ useDesktopAttentionReporter: () => undefined }));
vi.mock("@tanstack/react-router", () => ({ useNavigate: () => mocks.navigate, useParams: () => ({}), useSearch: () => ({}) }));
vi.mock("../hooks/useNotificationsQuery", () => ({
	useNotificationsQuery: (_status: NotificationListStatus) => query(local),
	useMarkAllNotificationsReadMutation: () => ({ isPending: false, mutateAsync: mocks.markLocal }),
	useClearNotificationMutation: () => ({ isPending: false, mutateAsync: mocks.clearLocal }),
	useClearAllNotificationsMutation: () => ({ isPending: false, mutateAsync: mocks.clearAllLocal }),
}));
vi.mock("../hooks/useRemoteNotifications", async (importOriginal) => ({
	...(await importOriginal<typeof import("../hooks/useRemoteNotifications")>()),
	connectRemoteNotificationStreams: () => () => undefined,
	remoteNotificationsQueryKey: (hostId: string, status: string) => ["remote-notifications", hostId, status],
	fetchRemoteNotificationsPage: (...args: unknown[]) => mocks.fetchOlder(...args),
	useRemoteNotificationHosts: (status: NotificationListStatus) => ({
		hosts: [
			{ hostId: "host-a", label: "Host A", data: { ...remotePage(status === "unread" ? [...remoteA, ...unreadOnlyA] : remoteA), nextCursor: status === "all" ? nextCursorA : unreadNextCursorA }, isError: false, isLoading: false },
			{ hostId: "host-b", label: "Host B", data: remoteErrorB ? undefined : remotePage(remoteB), isError: remoteErrorB, isLoading: false },
		],
		totalUnreadCount: status === "unread" ? remoteA.length + unreadOnlyA.length + remoteB.length : 0,
	}),
}));
vi.mock("../hooks/useWorkspaceQuery", () => ({
	useWorkspaceQuery: () => ({
		data: [{ id: "same-project", name: "Local project", sessions: [{ id: "same-session", title: "Local session", isTerminated: false }] }],
		isError: false, isSuccess: true, refetch: vi.fn(),
	}),
	useRemoteWorkspaces: () => ({
		data: [
			{ hostId: "host-a", id: "same-project", name: "Project A", sessions: [{ ...decisionFields(), hostId: "host-a", id: "same-session", title: "Session A", isTerminated: remoteTerminatedA }] },
			{ hostId: "host-b", id: "same-project", name: "Project B", sessions: [{ ...decisionFields(), hostId: "host-b", id: "same-session", title: "Session B", isTerminated: false }] },
		],
		failedHostIds: remoteWorkspaceFailed ? ["host-a"] : [], loadedProjectHostIds: ["host-a", "host-b"],
		loadedSessionHostIds: remoteSessionsReady ? ["host-a", "host-b"] : ["host-b"], refetch: vi.fn(),
	}),
	workspaceQueryKey: ["workspaces"],
	workspaceQueryKeyForHost: (hostId?: string) => (hostId ? ["remote-workspaces", hostId] : ["workspaces"]),
	cloudSessionsQueryKey: ["cloud-sessions"],
	cachedRemoteWorkspaces: () => undefined,
}));
vi.mock("../hooks/useCloudNotifications", () => ({
	useCloudNotifications: () => ({ data: { items: [], unreadCount: 0 }, unreadCount: 0, isLoading: false, markAllRead: vi.fn() }),
}));
vi.mock("../hooks/useRestoreSession", () => ({ useRestoreSession: () => vi.fn() }));
vi.mock("../lib/host-clients", () => ({
	clientForHost: (hostId: string) => mocks.clientForHost(hostId),
	clientForSessionHost: (hostId?: string) => mocks.clientForHost(hostId),
	baseUrlForHost: (id: string) => `http://127.0.0.1:48990/${id}`,
	connectedHosts: () => ["host-a", "host-b"],
	subscribeConnectedHosts: () => () => {},
}));

beforeEach(() => {
	for (const mock of Object.values(mocks)) mock.mockReset();
	remoteA = [hostA];
	remoteB = [hostB];
	unreadOnlyA = [];
	nextCursorA = undefined;
	unreadNextCursorA = undefined;
	remoteSessionsReady = true;
	remoteWorkspaceFailed = false;
	remoteTerminatedA = false;
	decisionSessions = false;
	remoteErrorB = false;
	useNotificationPreferencesStore.setState({ enabled: true, filters: { mutedKinds: [], mutedSources: [] }, loaded: true });
	mocks.markLocal.mockResolvedValue(1);
	mocks.markRemote.mockResolvedValue({ data: { updatedCount: 1 } });
	mocks.clearRemote.mockResolvedValue({ data: { notification: hostB }, response: { status: 200 } });
	mocks.clearLocal.mockResolvedValue(local);
	mocks.clearAllLocal.mockResolvedValue({ clearedCount: 1 });
	mocks.clientForHost.mockImplementation((hostId: string) => ({
		POST: (...args: unknown[]) => mocks.markRemote(hostId, ...args),
		DELETE: (...args: unknown[]) => mocks.clearRemote(hostId, ...args),
	}));
});

afterEach(() => vi.restoreAllMocks());

it("combines unread counts while keeping equal notification and session IDs tied to their hosts", async () => {
	const user = userEvent.setup();
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);

	await user.click(screen.getByRole("button", { name: "3 unread notifications" }));
	const panel = within(await screen.findByRole("dialog", { name: "Notifications" }));
	expect(panel.getAllByRole("listitem")).toHaveLength(3);
	expect(panel.getByText("Local ping")).toBeInTheDocument();
	expect(panel.getByText("A ping")).toBeInTheDocument();
	expect(panel.getByText("B ping")).toBeInTheDocument();

	await user.click(panel.getByText("B ping body"));
	expect(mocks.navigate).toHaveBeenCalledWith({
		to: "/host/$hostId/project/$projectId/session/$sessionId",
		params: { hostId: "host-b", projectId: "same-project", sessionId: "same-session" },
		state: { inputNotification: { sessionId: "remote:host-b:same-session", nonce: expect.any(String) } },
	});

	await user.click(screen.getByRole("button", { name: "3 unread notifications" }));
	await user.click(screen.getByRole("button", { name: "Clear notification: Host B: B ping" }));
	await waitFor(() => expect(mocks.clearRemote).toHaveBeenCalledTimes(1));
	expect(mocks.clearRemote).toHaveBeenCalledWith("host-b", "/api/v1/notifications/{id}", {
		params: { path: { id: "same-notification" } },
	});
	expect(mocks.clearLocal).not.toHaveBeenCalled();
	expect(mocks.navigate).toHaveBeenCalledTimes(1);
});

it("keeps current decisions separate from notifications across colliding hosts", async () => {
	decisionSessions = true;
	let resolved = false;
	let scmOffline = false;
	let olderPageFails = false;
	let stackReady!: () => void;
	const stack = new Promise<void>((done) => { stackReady = done; });
	const now = new Date().toISOString();
	const read = (host: string, path: string, before?: number) => {
		if (path.endsWith("/stack")) return stack.then(() => ({ data: {} }));
		if (path.endsWith("/pr") && scmOffline) throw new Error("Synthetic read failure");
		if (path.endsWith("/pr")) {
			const pr = { number: 4, url: "https://example.test/repo/pull/4", provider: "github", headSha: "abc", title: "Ship patch", state: "open",
				ci: { state: host === "host-a" ? "failing" : "passing", autoInjectCI: true, failingChecks: [] },
				review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedThreadCount: 0, unresolvedBy: [] }, mergeability: { state: "mergeable" },
				updatedAt: now, observedAt: now, ciObservedAt: now, reviewObservedAt: now };
			return { data: { prs: [pr, { ...pr, number: 5, url: "pr:5", review: { ...pr.review, unresolvedThreadCount: undefined } },
				{ ...pr, number: 6, url: "pr:6", reviewObservedAt: "2000-01-01T00:00:00Z" }] } };
		}
		if (!path.endsWith("/conversation")) throw new Error(`Unexpected read ${path}`);
		const activity = (kind: string, id: string, sequence: number, status: string, summary: string) => ({ id, requestId: id, turnId: "turn", sequence,
			activityKind: kind, status, summary, createdAt: now, detail: { schema: { properties: { region: { type: "string", title: "Region" } } },
				decisions: [{ id: "no", kind: "reject_once", label: "Deny" }, { id: "ok", kind: "allow_once", label: "Allow once" }] } });
		if (before && olderPageFails) throw new Error("Older history unavailable");
		const items = before ? [activity("approval", "old", 1, resolved ? "resolved" : "pending", "Older fixture"), activity("user_input", "first", 2, "pending", "First question")]
			: [activity("approval", "approval", 3, host === "host-a" ? "pending" : "resolved", "Run fixture"), activity("user_input", "second", 4, "pending", "Pick region")];
		return { data: { sessionId: "same-session", conversationId: "chat", controller: "busy", mode: "chat", latestSequence: 4,
			oldestSequence: before ? 1 : 3, hasMoreBefore: !before && host === "host-a", turns: [{ id: "turn", state: "running" }], activities: items, messages: [] } };
	};
	mocks.clientForHost.mockImplementation((host: string) => ({ GET: async (path: string, opts: { params: { query?: { beforeSequence?: number } } }) => read(host, path, opts.params.query?.beforeSequence), POST: (...args: unknown[]) => mocks.markRemote(host, ...args) }));
	const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	const panel = () => <QueryClientProvider client={client}><TooltipProvider><NotificationCenter /></TooltipProvider></QueryClientProvider>;
	const view = render(panel());
	const user = userEvent.setup();
	await user.click(screen.getByRole("button", { name: "3 unread notifications" }));
	await waitFor(() => expect(mocks.markRemote).toHaveBeenCalledTimes(2));
	await user.click(screen.getByRole("button", { name: "Decisions" }));
	const rows = within(await screen.findByRole("region", { name: "Current decisions" }));
	const approval = await rows.findByRole("button", { name: /Approval.*Run fixture.*Host A.*Project A/i });
	expect(rows.getAllByRole("button", { name: /Approval.*Run fixture/i })).toHaveLength(1);
	expect(await rows.findByRole("button", { name: /Question.*Pick region.*Host B.*Project B/i })).toBeEnabled();
	expect(await rows.findByRole("button", { name: /Manual merge.*#4.*Host B.*Project B/i })).toBeEnabled();
	expect(rows.queryByRole("button", { name: /Manual merge.*Host A/i })).toBeNull();
	expect(rows.queryByRole("button", { name: /Manual merge.*#(5|6)/i })).toBeNull();
	const older = await rows.findByRole("button", { name: /Approval.*Older fixture.*Host A/i });
	expect(rows.getByRole("button", { name: /Question.*First question/i })).toBeEnabled();
	expect(rows.getAllByRole("button", { name: /Question.*Pick region/i })).toHaveLength(2);
	older.focus();
	await user.keyboard("{Enter}");
	const card = await screen.findByRole("group", { name: "Do you want to run this command?", description: "Older fixture" });
	await waitFor(() => expect(within(card).getByRole("button", { name: /Allow once/ })).toHaveFocus());
	const sources = new Map<string, EventTarget>();
	class FixtureSource extends EventTarget {
		constructor(url: string) { super(); sources.set(url, this); }
		close() {}
	}
	vi.stubGlobal("EventSource", FixtureSource);
	const { createEventTransport } = await import("../lib/event-transport");
	const disconnect = createEventTransport(client).connect();
	try {
		const a = [...sources].find(([url]) => url.startsWith("http://127.0.0.1:48990/host-a/api/v1/events?after=latest"))![1];
		await act(async () => { a.dispatchEvent(new Event("cursor")); });
		await waitFor(() => expect(older).toBeEnabled());
		resolved = true;
		await act(async () => { a.dispatchEvent(new MessageEvent("session_updated", { data: JSON.stringify({ sessionId: "same-session", payload: { conversationId: "chat" } }) })); });
		await waitFor(() => expect(rows.queryByRole("button", { name: /Approval.*Older fixture/i })).toBeNull());
		expect(approval).toBeEnabled();
		expect(rows.getAllByRole("button", { name: /Question.*Pick region/i })).toHaveLength(2);
	} finally { disconnect(); vi.unstubAllGlobals(); }
	const question = rows.getByRole("button", { name: /Question.*Pick region.*Host B/i });
	question.focus();
	await user.keyboard("{Enter}");
	await waitFor(() => expect(screen.getByRole("textbox", { name: /Region/i })).toHaveFocus());
	olderPageFails = true;
	await user.click(approval);
	await waitFor(() => expect(approval).toBeDisabled());
	expect(screen.queryByRole("group", { name: "Do you want to run this command?", description: "Run fixture" })).toBeNull();
	remoteWorkspaceFailed = true;
	remoteSessionsReady = false;
	view.rerender(panel());
	expect(rows.getByRole("button", { name: /Question.*Host B/i })).toBeEnabled();
	const merge = rows.getByRole("button", { name: /Manual merge.*Host B/i });
	merge.focus();
	await user.keyboard("{Enter}");
	const mergeAction = await screen.findByRole("button", { name: /Squash.*#4/i });
	expect(mergeAction).toBeDisabled();
	expect(screen.getByRole("button", { name: /More actions for PR/i })).not.toHaveFocus();
	await act(async () => stackReady());
	await waitFor(() => expect(mergeAction).toHaveFocus());
	expect(mocks.markRemote).toHaveBeenCalledTimes(2); // Opening never answers, merges, or marks an extra notification.
	scmOffline = true;
	await act(async () => { await client.invalidateQueries({ queryKey: ["session-scm-summary", "host-b", "same-session"] }); });
	expect(merge).toBeDisabled();
	expect(screen.queryByRole("button", { name: /Squash.*#4/i })).toBeNull();
});

it("acknowledges each remote inbox on its own host when opened", async () => {
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);
	await userEvent.click(screen.getByRole("button", { name: "3 unread notifications" }));

	await waitFor(() => expect(mocks.markRemote).toHaveBeenCalledTimes(2));
	expect(mocks.markRemote).toHaveBeenCalledWith("host-a", "/api/v1/notifications/read-all", {
		body: { ids: ["same-notification"] },
	});
	expect(mocks.markRemote).toHaveBeenCalledWith("host-b", "/api/v1/notifications/read-all", {
		body: { ids: ["same-notification"] },
	});
	expect(mocks.markLocal).toHaveBeenCalledTimes(1);
	expect(mocks.markLocal).toHaveBeenCalledWith(["same-notification"]);
});

it("shows and acknowledges unread remote rows beyond the first history page", async () => {
	remoteA = [];
	remoteB = [];
	unreadOnlyA = [{ ...notification("Older unread A"), id: "older-unread" }];
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);
	await userEvent.click(screen.getByRole("button", { name: "2 unread notifications" }));
	expect(await screen.findByText("Older unread A")).toBeInTheDocument();
	await waitFor(() => expect(mocks.markRemote).toHaveBeenCalledWith("host-a", "/api/v1/notifications/read-all", {
		body: { ids: ["older-unread"] },
	}));
});

it("clears each connected host when Clear all is clicked", async () => {
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);
	await userEvent.click(screen.getByRole("button", { name: "3 unread notifications" }));
	await userEvent.click(screen.getByRole("button", { name: "Clear all" }));
	await waitFor(() => expect(mocks.clearRemote).toHaveBeenCalledTimes(2));
	expect(mocks.clearAllLocal).toHaveBeenCalledTimes(1);
	expect(mocks.clearRemote).toHaveBeenCalledWith("host-a", "/api/v1/notifications");
	expect(mocks.clearRemote).toHaveBeenCalledWith("host-b", "/api/v1/notifications");
});

it("waits for Retry after a remote read failure instead of repeatedly sending it", async () => {
	mocks.markRemote.mockImplementation(async (hostId: string) => {
		if (hostId === "host-b") throw new Error("offline");
		return { data: { updatedCount: 1 } };
	});
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);
	await userEvent.click(screen.getByRole("button", { name: "3 unread notifications" }));
	await screen.findByText("Host B: offline");
	expect(mocks.markRemote).toHaveBeenCalledTimes(2);
	await userEvent.click(screen.getByRole("button", { name: "Retry" }));
	await waitFor(() => expect(mocks.markRemote).toHaveBeenCalledTimes(3));
});

it("warns when one remote inbox fails without hiding healthy rows", async () => {
	remoteErrorB = true;
	const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	const invalidate = vi.spyOn(client, "invalidateQueries");
	render(<QueryClientProvider client={client}><TooltipProvider><NotificationCenter /></TooltipProvider></QueryClientProvider>);
	await userEvent.click(screen.getByRole("button", { name: "3 unread notifications" }));
	expect(screen.getByText("A ping")).toBeInTheDocument();
	expect(screen.getByText("Could not load notifications.")).toBeInTheDocument();
	await userEvent.click(screen.getByRole("button", { name: "Retry" }));
	expect(invalidate).toHaveBeenCalledWith({ queryKey: ["remote-notifications", "host-b", "all"] });
});

it("loads and acknowledges older notifications from the correct host", async () => {
	nextCursorA = "older-a";
	const older = { ...notification("Older A ping"), id: "older-notification", createdAt: "2026-09-29T10:00:00Z" };
	mocks.fetchOlder.mockResolvedValue(remotePage([older]));
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);
	await userEvent.click(screen.getByRole("button", { name: "3 unread notifications" }));
	await userEvent.click(screen.getByRole("button", { name: "Load earlier from Host A" }));
	await screen.findByText("Older A ping");
	expect(mocks.fetchOlder).toHaveBeenCalledWith("host-a", "all", "older-a");
	await waitFor(() => expect(mocks.markRemote).toHaveBeenCalledWith("host-a", "/api/v1/notifications/read-all", {
		body: { ids: ["older-notification"] },
	}));
	expect(screen.queryByRole("button", { name: "Load earlier from Host A" })).not.toBeInTheDocument();
	await userEvent.click(screen.getByRole("button", { name: "Clear notification: Host A: Older A ping" }));
	await waitFor(() => expect(screen.queryByText("Older A ping")).not.toBeInTheDocument());
});

it("still offers older notifications from a host when every loaded row is hidden", async () => {
	nextCursorA = "older-a";
	useNotificationPreferencesStore.setState({ filters: { mutedKinds: ["needs_input"], mutedSources: [] } });
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);
	await userEvent.click(screen.getByRole("button", { name: "Notifications" }));

	expect(await screen.findByRole("button", { name: "Load earlier from Host A" })).toBeInTheDocument();
	expect(screen.queryByText("No notifications yet")).not.toBeInTheDocument();
});

it("drops older pages when polling moves the first-page cursor", async () => {
	nextCursorA = "older-a";
	const older = { ...notification("Older A ping"), id: "older-notification" };
	mocks.fetchOlder.mockResolvedValue(remotePage([older]));
	const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	const panel = () => <QueryClientProvider client={queryClient}><TooltipProvider><NotificationCenter /></TooltipProvider></QueryClientProvider>;
	const view = render(panel());
	await userEvent.click(screen.getByRole("button", { name: "3 unread notifications" }));
	await userEvent.click(screen.getByRole("button", { name: "Load earlier from Host A" }));
	await screen.findByText("Older A ping");
	remoteA = [{ ...notification("New A ping"), id: "new-a" }, hostA];
	nextCursorA = "new-boundary";
	view.rerender(panel());
	await waitFor(() => expect(screen.queryByText("Older A ping")).not.toBeInTheDocument());
	await userEvent.click(screen.getByRole("button", { name: "Load earlier from Host A" }));
	expect(mocks.fetchOlder).toHaveBeenLastCalledWith("host-a", "all", "new-boundary");
});

it("ignores an older-page response after Clear all", async () => {
	nextCursorA = "older-a";
	let resolveOlder!: (page: NotificationsPage) => void;
	mocks.fetchOlder.mockImplementation(() => new Promise<NotificationsPage>((resolve) => { resolveOlder = resolve; }));
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);
	await userEvent.click(screen.getByRole("button", { name: "3 unread notifications" }));
	await userEvent.click(screen.getByRole("button", { name: "Load earlier from Host A" }));
	await userEvent.click(screen.getByRole("button", { name: "Clear all" }));
	await act(async () => resolveOlder(remotePage([{ ...notification("Cleared older A"), id: "older-notification" }])));
	expect(screen.queryByText("Cleared older A")).not.toBeInTheDocument();
});

it("does not open or restore remote sessions until their status is trustworthy", async () => {
	remoteSessionsReady = false;
	remoteWorkspaceFailed = true;
	remoteTerminatedA = true;
	render(
		<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
			<TooltipProvider><NotificationCenter /></TooltipProvider>
		</QueryClientProvider>,
	);
	await userEvent.click(screen.getByRole("button", { name: "3 unread notifications" }));
	await userEvent.click(screen.getByText("A ping body"));
	expect(mocks.navigate).not.toHaveBeenCalled();
	expect(screen.queryByRole("button", { name: "Restore session" })).not.toBeInTheDocument();
});

it("shows only new remote OS notifications and opens their host-qualified session on click", async () => {
	const shown = vi.spyOn(aoBridge.notifications, "show").mockResolvedValue(undefined);
	let click: ((id: string) => void) | undefined;
	vi.spyOn(aoBridge.notifications, "onClick").mockImplementation((handler) => {
		click = handler;
		return () => undefined;
	});
	const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	const runtime = () => <QueryClientProvider client={queryClient}><NotificationRuntime /></QueryClientProvider>;
	const view = render(runtime());
	expect(shown).not.toHaveBeenCalled();

	const newest: NotificationDTO = {
		...notification("New B ping"),
		id: "new-notification",
		sessionId: "new-session",
		target: { kind: "session", sessionId: "new-session" },
	};
	remoteB = [newest];
	queryClient.setQueryData(["remote-notifications", "host-b", "unread"], remotePage(remoteB));
	view.rerender(runtime());
	await waitFor(() => expect(shown).toHaveBeenCalledTimes(1));
	expect(shown).toHaveBeenCalledWith(expect.objectContaining({
		id: "remote-notification:host-b:new-notification",
		title: "Host B: New B ping",
	}));
	remoteB = [hostB];
	view.rerender(runtime());
	expect(shown).toHaveBeenCalledTimes(1);
	queryClient.setQueryData(["remote-notifications", "host-b", "unread"], remotePage([]));
	await act(async () => click?.("remote-notification:host-b:new-notification"));
	expect(mocks.navigate).toHaveBeenCalledWith({
		to: "/host/$hostId/project/$projectId/session/$sessionId",
		params: { hostId: "host-b", projectId: "same-project", sessionId: "new-session" },
		state: { inputNotification: { sessionId: "remote:host-b:new-session", nonce: expect.any(String) } },
	});
});

it.each([
	{ initialAt: "2026-09-30T10:00:00Z", historyAt: "2026-09-29T10:00:00Z", arrivalAt: "2026-09-29T10:00:00Z", arrivalId: "zz-new-arrival" },
	{ initialAt: "2026-09-30T10:00:00Z", historyAt: "2026-09-30T10:00:00Z", arrivalAt: "2026-09-30T10:00:00Z", arrivalId: "zz-new-arrival" },
	{ initialAt: "2026-09-30T10:00:00.123456789Z", historyAt: "2026-09-30T10:00:00.123456788Z", arrivalAt: "2026-09-30T10:00:00.123456790Z", arrivalId: "a-new-arrival" },
])("does not alert on paged history at $historyAt, but still alerts on new rows", async ({ initialAt, historyAt, arrivalAt, arrivalId }) => {
	const shown = vi.spyOn(aoBridge.notifications, "show").mockResolvedValue(undefined);
	remoteA = Array.from({ length: 100 }, (_, index) => ({ ...hostA, id: `recent-${index}`, createdAt: initialAt }));
	unreadNextCursorA = "older-unread";
	remoteB = [];
	const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	const runtime = () => <QueryClientProvider client={queryClient}><NotificationRuntime /></QueryClientProvider>;
	const view = render(runtime());
	expect(shown).not.toHaveBeenCalled();
	// Both a streaming API read and the desktop's own read refetch the unread
	// query. Its next page consists of historical rows the runtime never saw.
	remoteA = Array.from({ length: 100 }, (_, index) => ({
		...hostA, id: `older-${index}`, createdAt: historyAt,
	}));
	view.rerender(runtime());
	expect(shown).not.toHaveBeenCalled();
	remoteA = [{ ...hostA, id: arrivalId, createdAt: arrivalAt }, ...remoteA];
	view.rerender(runtime());
	await waitFor(() => expect(shown).toHaveBeenCalledTimes(1));
	expect(shown).toHaveBeenCalledWith(expect.objectContaining({ id: `remote-notification:host-a:${arrivalId}` }));
});

it.each([false, true])("alerts on out-of-order new rows inside the observed page (has earlier history: %s)", async (paginated) => {
	const shown = vi.spyOn(aoBridge.notifications, "show").mockResolvedValue(undefined);
	remoteA = [
		{ ...hostA, id: "newest", createdAt: "2026-09-30T10:00:30Z" },
		{ ...hostA, id: "oldest-loaded", createdAt: "2026-09-30T10:00:00Z" },
	];
	unreadNextCursorA = paginated ? "older-unread" : undefined;
	remoteB = [];
	const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	const runtime = () => <QueryClientProvider client={queryClient}><NotificationRuntime /></QueryClientProvider>;
	const view = render(runtime());
	const arrived = { ...hostA, id: "out-of-order", createdAt: "2026-09-30T10:00:15Z" };
	remoteA = [remoteA[0], arrived, remoteA[1]];
	view.rerender(runtime());
	await waitFor(() => expect(shown).toHaveBeenCalledWith(expect.objectContaining({ id: "remote-notification:host-a:out-of-order" })));
	expect(shown).toHaveBeenCalledTimes(1);
});

it("keeps alerting when a paginated remote host sends an unparsable timestamp", async () => {
	const shown = vi.spyOn(aoBridge.notifications, "show").mockResolvedValue(undefined);
	remoteA = [
		{ ...hostA, id: "newest", createdAt: "2026-09-30T10:00:30Z" },
		{ ...hostA, id: "malformed", createdAt: "not-a-timestamp" },
	];
	unreadNextCursorA = "older-unread";
	remoteB = [];
	const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	const runtime = () => <QueryClientProvider client={queryClient}><NotificationRuntime /></QueryClientProvider>;
	const view = render(runtime());
	const arrived = { ...hostA, id: "also-malformed", createdAt: "" };
	remoteA = [arrived, ...remoteA];
	view.rerender(runtime());
	await waitFor(() => expect(shown).toHaveBeenCalledWith(expect.objectContaining({ id: "remote-notification:host-a:also-malformed" })));
	expect(shown).toHaveBeenCalledTimes(1);
});
