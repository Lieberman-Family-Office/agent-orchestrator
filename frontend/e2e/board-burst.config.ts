import { defineConfig } from "@playwright/test";

// Do not use dev:web here: VITE_NO_ELECTRON=1 bypasses the real session API.
const port = Number(process.env.AO_E2E_PORT ?? 5189);
export default defineConfig({
	testDir: ".", testMatch: "board-burst.spec.ts", workers: 1, retries: 0,
	use: { baseURL: `http://127.0.0.1:${port}` },
	webServer: {
		command: `node node_modules/vite/bin/vite.js --config vite.renderer.config.ts --host 127.0.0.1 --port ${port} --strictPort`,
		cwd: "..", env: { VITE_NO_ELECTRON: "0", AO_DEV_API_TARGET: "http://127.0.0.1:0" }, port, reuseExistingServer: false, timeout: 120_000,
	},
});
