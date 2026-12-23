import { useEffect } from "react";
import { useTranslation } from "react-i18next";
import { useAgentReadinessQuery } from "../hooks/useAgentReadinessQuery";
import { useUiStore } from "../stores/ui-store";
import { Button } from "./ui/button";

/** Shown on Home after a skipped agent setup, until an agent is ready or it is dismissed. */
export function AgentSetupReminder() {
	const { t } = useTranslation();
	const skipped = useUiStore((state) => state.agentSetupSkipped);
	const clear = useUiStore((state) => state.setAgentSetupSkipped);
	const openSettings = useUiStore((state) => state.openGlobalSettings);
	const readiness = useAgentReadinessQuery(skipped);
	const agents = readiness.isSuccess ? readiness.data?.agents : undefined;
	const ready = agents?.some((agent) => agent.effectiveReadiness === "ready"
		&& agent.installation.freshness === "fresh" && agent.authentication.freshness === "fresh");
	useEffect(() => { if (skipped && ready) clear(false); }, [clear, ready, skipped]);
	if (!skipped || !agents?.every((agent) => agent.effectiveReadiness === "not_ready"
		&& agent.installation.freshness === "fresh"
		&& (agent.installation.state === "not_installed" || agent.authentication.freshness === "fresh"))) return null;
	return (
		<div className="flex flex-wrap items-center gap-2 text-sm">
			<Button variant="link" role="link" onClick={() => openSettings("harness", { harnessView: "local" })}>
				{t("home.finishAgentSetup")}
			</Button>
			<Button variant="quiet" size="sm" onClick={() => clear(false)}>{t("home.dismissSetupReminder")}</Button>
		</div>
	);
}
