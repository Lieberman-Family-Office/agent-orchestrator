import { defineConfig } from "vite";
import { sentrySourceMaps } from "./vite.sentry";

const sentry = sentrySourceMaps();

// Keep node:sqlite external so Electron loads its built-in SQLite module at runtime.
export default defineConfig({
	// Only published builds initialize Sentry; private builds retain manual updates.
	define: {
		"process.env.AO_MANUAL_UPDATES": JSON.stringify(process.env.AO_MANUAL_UPDATES === "true" ? "true" : "false"),
		"process.env.AO_PUBLISHED_BUILD": JSON.stringify(process.env.AO_PUBLISHED_BUILD === "1" ? "1" : ""),
	},
	plugins: sentry.plugins,
	build: {
		sourcemap: sentry.sourcemap,
		rollupOptions: {
			external: ["node:sqlite"],
		},
	},
});
