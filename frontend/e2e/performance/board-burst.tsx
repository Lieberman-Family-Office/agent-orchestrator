import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { SessionsBoardGridView } from "@aoagents/product-ui";
import { createRoot } from "react-dom/client";
import { I18nextProvider, useTranslation } from "react-i18next";
import { BoardSessionCardAdapter, sessionsBoardLabels } from "../../src/renderer/components/SessionsBoardAdapters";
import { TooltipProvider } from "../../src/renderer/components/ui/tooltip";
import { useWorkspacePolling, workspaceQueryOptions } from "../../src/renderer/hooks/useWorkspaceQuery";
import { appI18n } from "../../src/renderer/i18n";
import { setApiBaseUrl } from "../../src/renderer/lib/api-client";
import { createEventTransport } from "../../src/renderer/lib/event-transport";
import { boardKanbanColumnOrder, getKanbanColumnView } from "../../src/renderer/lib/session-presentation";
import "../../src/renderer/styles.css";

// The fixture mounts the desktop grid and cards without shell startup or cloud services.
function Board() {
	const { t } = useTranslation();
	useWorkspacePolling();
	const { data } = useQuery(workspaceQueryOptions);
	return <SessionsBoardGridView columns={boardKanbanColumnOrder.map(c => getKanbanColumnView(c, t))} labels={sessionsBoardLabels(t, false)} sessions={data?.find(p => p.id === "burst")?.sessions ?? []} renderSessionCard={session => <BoardSessionCardAdapter session={session} onOpen={() => {}} />} />;
}
export function mount(url: string) {
	const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	setApiBaseUrl(url);
	const disconnect = createEventTransport(client).connect();
	window.addEventListener("pagehide", disconnect, { once: true });
	createRoot(document.getElementById("root")!).render(<QueryClientProvider client={client}><I18nextProvider i18n={appI18n}><TooltipProvider><Board /></TooltipProvider></I18nextProvider></QueryClientProvider>);
}
