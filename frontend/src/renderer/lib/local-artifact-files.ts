import { hashKey } from "@tanstack/react-query";
import { AoError } from "../../../../packages/shared/telemetry/ao-error";
import { appI18n } from "../i18n";
import { STANDALONE_WORKSPACE_ID, type WorkspaceSession } from "../types/workspace";
import { apiClient, getApiBaseUrl } from "./api-client";

export const localArtifactFilesKey = (sessionId: string) => ["local-artifact-files", sessionId] as const;

export async function readLocalArtifactFiles(session: WorkspaceSession, signal?: AbortSignal) {
	if (session.artifactSummary && session.artifactSummary.baseUrl !== getApiBaseUrl()) throw new AoError("ARTIFACT_SESSION_CHANGED", appI18n.t("board.resumeChanged"));
	const { data, error } = await apiClient.GET("/api/v1/sessions/{sessionId}", {
		params: { path: { sessionId: session.id } }, signal,
	});
	const row = data?.session;
	if (error || !row || row.artifactFilesOmitted) throw new AoError("ARTIFACT_LIST_READ_FAILED", appI18n.t("artifacts.accessError"));
	if ((session.artifactSummary && session.artifactSummary.baseUrl !== getApiBaseUrl()) || row.id !== session.id ||
		(row.projectId || STANDALONE_WORKSPACE_ID) !== session.workspaceId || row.createdAt !== session.createdAt) {
		throw new AoError("ARTIFACT_SESSION_CHANGED", appI18n.t("board.resumeChanged"));
	}
	return row;
}

export async function verifyLocalArtifactDeletion(session: WorkspaceSession, deleteFiles: boolean) {
	if (session.hostId || session.cloud) return;
	if (!session.createdAt && !session.artifactSummary) return;
	if (!session.createdAt || (deleteFiles && (session.artifactFilesPending || !session.artifactFiles?.length))) {
		throw new AoError("ARTIFACT_SESSION_CHANGED", appI18n.t("board.resumeChanged"));
	}
	const fresh = await readLocalArtifactFiles(session);
	if (Boolean(fresh.isTerminated) !== Boolean(session.isTerminated) ||
		(deleteFiles && hashKey(session.artifactFiles ?? []) !== hashKey(fresh.artifactFiles ?? []))) {
		throw new AoError("ARTIFACT_SESSION_CHANGED", appI18n.t("board.resumeChanged"));
	}
}
