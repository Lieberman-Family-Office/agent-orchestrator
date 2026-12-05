import { render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { expect, it, vi } from "vitest";
import { PRSummaryCard } from "../components/SessionInspector";
import type { SessionPRSummary } from "../hooks/useSessionScmSummary";
import type { WorkspaceSession } from "../types/workspace";
import { sessionPRDisplaySummaries } from "./pr-display";

vi.mock("../hooks/useCloudCp", () => ({ useCloudCp: () => ({ client: {}, baseUrl: "", ready: false }) }));
vi.mock("../hooks/useCloudSessionLive", () => ({ useCloudSessionLive: () => undefined }));

const updatedAt = "2026-12-04T12:00:00Z";
const session: WorkspaceSession = {
	id: "w3", workspaceId: "fixture", workspaceName: "fixture", provider: "codex", title: "Fixture", status: "review_pending", updatedAt,
	prs: [{ url: "https://github.com/example/fixture/pull/7", number: 7, state: "open", ci: "passing", review: "approved", mergeability: "mergeable", reviewComments: false, updatedAt }],
};
const [fallback] = sessionPRDisplaySummaries(session);
const client = new QueryClient();
function card(pr: SessionPRSummary) {
	return <QueryClientProvider client={client}><PRSummaryCard canOpenReviews={false} cloudOrgId="fixture" onOpenReviews={() => undefined} pr={pr} sessionId="w3" /></QueryClientProvider>;
}

it("does not turn a session update into head, CI or review observations", () => {
	expect(fallback.updatedAt).toBe(updatedAt);
	expect([fallback.observedAt, fallback.ciObservedAt, fallback.reviewObservedAt]).toEqual([undefined, undefined, undefined]);
	render(card(fallback));
	for (const label of ["Head unknown", "CI freshness unknown", "Review freshness unknown"]) expect(screen.getByText(label)).toBeTruthy();
});

it("keeps provider failures visible after a successful summary GET", () => {
	const [pr] = sessionPRDisplaySummaries(session, [{ ...fallback, headSha: "11111111", evidenceStale: true }], false);
	render(card(pr));
	expect(screen.getByText("Refresh failed. Showing stale evidence.")).toBeTruthy();
	expect(screen.queryByRole("button", { name: "Merge PR #7" })).toBeNull();
});

it("keeps last observations on refresh failure and drops them for a different head", () => {
	const first = { ...fallback, headSha: "1111111111111111111111111111111111111111", ciObservedAt: "2026-12-04T10:00:00Z", reviewObservedAt: "2026-12-04T11:00:00Z" };
	const view = render(card(first));
	expect(screen.getByText(/Head 1111111/)).toBeTruthy();
	const times = () => Array.from(view.container.querySelectorAll("time[datetime]"), node => node.getAttribute("datetime"));
	expect(times()).toEqual([first.ciObservedAt, first.reviewObservedAt]);
	view.rerender(card(sessionPRDisplaySummaries(session, [first], true)[0]));
	expect(screen.getByText("Refresh failed. Showing stale evidence.")).toBeTruthy();
	expect(times()).toEqual([first.ciObservedAt, first.reviewObservedAt]);
	expect(screen.queryByRole("button", { name: "Merge PR #7" })).toBeNull();
	const next = { ...fallback, headSha: "2222222222222222222222222222222222222222" };
	view.rerender(card(sessionPRDisplaySummaries(session, [next])[0]));
	expect(screen.getByText(/Head 2222222/)).toBeTruthy();
	expect(times()).toEqual([]);
	expect(screen.getByText("CI freshness unknown")).toBeTruthy();
	expect(screen.getByText("Review freshness unknown")).toBeTruthy();
	expect(screen.queryByText(/stale evidence/)).toBeNull();
});
