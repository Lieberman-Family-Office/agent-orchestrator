import { useTranslation } from "react-i18next";
import type { SessionPRSummary } from "../hooks/useSessionScmSummary";

export function PREvidence({ pr }: { pr: SessionPRSummary }) {
	const { t, i18n } = useTranslation();
	const head = pr.headSha?.trim();
	return (
		<div className="flex flex-wrap gap-x-3 gap-y-1 text-xs text-muted-foreground tabular-nums">
			{pr.evidenceStale && <span className="basis-full text-warning">{t("pr.evidence.stale")}</span>}
			<span title={head}>{head ? t("pr.evidence.head", { sha: head.slice(0, 8) }) : t("pr.evidence.headUnknown")}</span>
			{(["ci", "review"] as const).map((source) => {
				const at = source === "ci" ? pr.ciObservedAt : pr.reviewObservedAt;
				const date = head && at && !at.startsWith("0001-") ? new Date(at) : undefined;
				return date && Number.isFinite(date.getTime()) ? (
					<time key={source} dateTime={at} title={at}>{t(`pr.evidence.${source}`, { time: date.toLocaleString(i18n.language, { dateStyle: "short", timeStyle: "short" }) })}</time>
				) : <span key={source}>{t(`pr.evidence.${source}Unknown`)}</span>;
			})}
		</div>
	);
}
