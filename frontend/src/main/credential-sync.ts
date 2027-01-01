// Fills Cloud secrets from AWS Parameter Store and saved passwords from LastPass, hourly.
// Off until <AO data dir>/credential-sync.json exists. That file holds names and rules, never a value:
//   { "secrets": [{ "parameter": "/og/web/exa/api_key", "name": "EXA_API_KEY", "mode": "proxy", "hosts": ["api.exa.ai"],
//       "injection": { "kind": "header", "header": "x-api-key", "template": "{value}" } }], "lastpass": true }
// LastPass signs in with the saved password for lastpass.com, which agents are never offered.
import { execFile } from "node:child_process";
import { mkdir, readFile, stat } from "node:fs/promises";
import path from "node:path";
import { AoError } from "../../../packages/shared/telemetry/ao-error";
import type { CloudCpCreateSecretRequest, CloudCpMeResponse, CloudCpSecretList } from "../renderer/lib/cloud-cp";
import { selectActiveOrganization } from "../renderer/lib/cloud-offering";
import type { LastPassLogin, VaultStore } from "./browser-vault-store";
import type { CloudCpProxy } from "./cloud-cp-proxy";

const SYNC_EVERY_MS = 60 * 60_000;
const FIRST_SYNC_MS = 60_000;
const SSM_NAMES_PER_CALL = 10;
const WORKER_LOGINS = "/lfo/logins";

export type RunTool = (file: string, args: string[], options?: { input?: string; env?: NodeJS.ProcessEnv }) => Promise<string>;
export type SecretRule = Omit<CloudCpCreateSecretRequest, "value"> & { parameter: string };
/** workerLogins is the KMS key that encrypts the saved logins for Coder workers. Without it they are not copied. */
type Config = { secrets?: SecretRule[]; lastpass?: boolean; workerLogins?: string };
type Parameter = { Name: string; Value: string; LastModifiedDate: string };

const messageOf = (error: unknown) => (error instanceof Error ? error.message : String(error));
/** lpass prints each byte of a non-ASCII character as \uffffffXX, because its char is signed. */
const unmangle = (text: string) => text.replace(/(?:\uffffff[0-9a-f]{2})+/g, (bytes) => Buffer.from(bytes.replaceAll("\uffffff", ""), "hex").toString("utf8"));

/** Runs a tool without a shell. Input goes through stdin, and a failure carries only the tool's own error line. */
export function toolRunner(env: () => NodeJS.ProcessEnv): RunTool {
	return (file, args, options = {}) => new Promise((resolve, reject) => {
		const child = execFile(file, args, { env: { ...env(), ...options.env }, timeout: 120_000, maxBuffer: 64 * 1024 * 1024 }, (error, stdout, stderr) => {
			if (!error) return resolve(stdout);
			if (error.code === "ENOENT") return reject(new AoError("CREDENTIAL_SYNC_TOOL_MISSING", `${file} is not installed`));
			// A refused lpass sign-in gives the reason above its next prompt, and ends with a generic error.
			const refusal = args[0] === "login" ? [...stderr.matchAll(/\n(.+)\nMaster Password: /g)].at(-1)?.[1] : undefined;
			const said = refusal ?? [...stderr.matchAll(/Error: (.*)/g)].at(-1)?.[1] ?? stderr.trim().split("\n").at(-1);
			reject(new AoError("CREDENTIAL_SYNC_TOOL_FAILED", said || `${file} failed`));
		});
		// A tool that exits before reading its input must not crash the app.
		child.stdin?.on("error", () => undefined);
		child.stdin?.end(options.input ?? "");
	});
}

export type CloudRequest = <T>(method: string, route: string, body?: unknown, headers?: Record<string, string>) => Promise<T>;

export function cloudRequester(proxy: Pick<CloudCpProxy, "request">, controlPlaneUrl: () => Promise<string | null | undefined>): CloudRequest {
	return async <T>(method: string, route: string, body?: unknown, headers?: Record<string, string>) => {
		const baseUrl = await controlPlaneUrl();
		if (!baseUrl) throw new AoError("CLOUD_NOT_CONFIGURED", "No Orchestrator Cloud control plane is configured");
		const response = await proxy.request({
			baseUrl, method, path: `/api/cloud/v1${route}`,
			headers: { ...headers, ...(body ? { "Content-Type": "application/json" } : {}) },
			...(body ? { body: JSON.stringify(body) } : {}),
		});
		if (response.status === 401) throw new AoError("CLOUD_SIGNED_OUT", "Sign in to Orchestrator Cloud");
		if (response.status < 200 || response.status >= 300) throw new AoError("CREDENTIAL_SYNC_REFUSED", `Orchestrator Cloud answered ${response.status}`);
		return JSON.parse(response.body) as T;
	};
}

/** Adds each listed secret, and sends it again when its AWS value or the rules file is newer. Never removes one. */
export async function syncSecrets(run: RunTool, cloud: CloudRequest, rules: SecretRule[], rulesChangedAt: number): Promise<number> {
	const parameters = new Map<string, Parameter>();
	for (let at = 0; at < rules.length; at += SSM_NAMES_PER_CALL) {
		const names = rules.slice(at, at + SSM_NAMES_PER_CALL).map((rule) => rule.parameter);
		const found = JSON.parse(await run("aws", ["ssm", "get-parameters", "--with-decryption", "--output", "json", "--names", ...names])) as { Parameters: Parameter[] };
		for (const parameter of found.Parameters) parameters.set(parameter.Name, parameter);
	}
	const me = await cloud<CloudCpMeResponse>("GET", "/me");
	const org = selectActiveOrganization(me.organizations, me.activeOrganizationId);
	if (!org) throw new AoError("CREDENTIAL_SYNC_NO_ORG", "This account has no Orchestrator Cloud organization");
	const route = `/orgs/${encodeURIComponent(org.id)}/me/secrets`;
	const saved = new Map((await cloud<CloudCpSecretList>("GET", route)).secrets.map((secret) => [secret.name, secret]));
	let sent = 0;
	const failed: string[] = [];
	for (const { parameter, name, ...rule } of rules) {
		const source = parameters.get(parameter);
		if (!source) {
			failed.push(`${name}: ${parameter} is not in AWS`);
			continue;
		}
		const current = saved.get(name);
		const changed = !current || Date.parse(source.LastModifiedDate) > Date.parse(current.valueUpdatedAt) ||
			rulesChangedAt > Date.parse(current.updatedAt) || (current.hint !== undefined && !source.Value.endsWith(current.hint));
		if (!changed) continue;
		try {
			if (current) await cloud("PUT", `${route}/${encodeURIComponent(name)}`, { value: source.Value, ...rule }, { "If-Match": current.updatedAt });
			else await cloud("POST", route, { name, value: source.Value, ...rule });
			sent += 1;
		} catch (error) {
			failed.push(`${name}: ${messageOf(error)}`);
		}
	}
	if (failed.length) throw new AoError("CREDENTIAL_SYNC_INCOMPLETE", failed.join("; "));
	return sent;
}

export type LastPassAccount = { username: string; password: string; code?: string };

/**
 * Reads every web login. The master password goes in through stdin for each command and lpass's agent stays off:
 * while that agent runs, any program of this user, a coding agent included, can print every password.
 */
export async function readLastPass(run: RunTool, home: string, account: LastPassAccount, signIn: (attempt: () => Promise<unknown>) => Promise<unknown>): Promise<LastPassLogin[]> {
	const lpass = (args: string[], input = `${account.password}\n`) =>
		run("lpass", args, { input, env: { LPASS_HOME: home, LPASS_AGENT_DISABLE: "1", LPASS_DISABLE_PINENTRY: "1" } });
	const list = () => lpass(["ls", "--sync=now", "--color=never", "--format=%ai %al"]);
	const listed = await list().catch(async (error: unknown) => {
		if (!/lpass login/.test(messageOf(error))) throw error;
		await signIn(() => lpass(["login", "--trust", "--color=never", account.username], `${account.password}\n${account.code ? `${account.code}\n` : ""}`));
		return list();
	});
	// http://sn is a secure note and http://group a folder.
	const ids = [...listed.matchAll(/^(\d+) (?!http:\/\/(?:sn|group)?\s*$)\S/gm)].map((match) => match[1]);
	const show = async (batch: string[]): Promise<LastPassLogin[]> => {
		if (batch.length === 0) return [];
		try {
			const rows = JSON.parse(await lpass(["show", "--sync=no", "--json", "--expand-multi", "--color=never", ...batch])) as LastPassLogin[];
			return rows.map(({ id, name, url, username, password }) => ({ id, name: unmangle(name), url: unmangle(url), username: unmangle(username), password: unmangle(password) }));
		} catch (error) {
			// One entry that asks for the master password again, or cannot be decrypted, fails its whole batch. It is left out.
			if (!/protected entry|AES/.test(messageOf(error))) throw error;
			if (batch.length === 1) return [];
			const half = batch.length >> 1;
			return [...await show(batch.slice(0, half)), ...await show(batch.slice(half))];
		}
	};
	return show(ids);
}

/**
 * Makes the Parameter Store copy match the saved logins, for Coder workers to look up. This Mac's AWS user may encrypt
 * with the key but not decrypt, so a changed login is found by its date.
 */
export async function syncWorkerLogins(run: RunTool, vault: Pick<VaultStore, "workerLogins">, key: string): Promise<{ sent: number; removed: number }> {
	const read = async () => new Map<string, { origin: string; updatedAt: string }>((await vault.workerLogins()).flatMap(({ id, origins, ...login }) =>
		origins.map((origin) => [`${WORKER_LOGINS}/${new URL(origin).host.replace(/[^\w.-]/g, "_")}/${id}`, { origin, ...login }] as const)));
	const wanted = await read();
	if (wanted.size === 0) throw new AoError("CREDENTIAL_SYNC_NO_LOGINS", "there are no saved passwords, so nothing was changed");
	const listed = JSON.parse(await run("aws", ["ssm", "get-parameters-by-path", "--path", WORKER_LOGINS, "--recursive", "--output", "json", "--query", "Parameters[].[Name,LastModifiedDate]"])) as [string, string][];
	const copied = new Map(listed.map(([name, modified]) => [name, Date.parse(modified)]));
	// Removed logins go first, so a login that cannot be sent never keeps an old one readable.
	const gone = [...copied.keys()].filter((name) => !wanted.has(name));
	for (let at = 0; at < gone.length; at += SSM_NAMES_PER_CALL) {
		await run("aws", ["ssm", "delete-parameters", "--names", ...gone.slice(at, at + SSM_NAMES_PER_CALL)]);
	}
	let sent = 0;
	const failed: string[] = [];
	for (const [name, { updatedAt }] of wanted) {
		if ((copied.get(name) ?? 0) > Date.parse(updatedAt)) continue;
		// The first copy takes minutes. Read again, so a login saved meanwhile is not sent with its old password.
		const login = (await read()).get(name);
		if (!login) continue;
		// ASCII only, because aws reads the value in whatever encoding the app's environment names.
		const input = JSON.stringify(login).replace(/[\u0080-\uffff]/g, (char) => `\\u${char.charCodeAt(0).toString(16).padStart(4, "0")}`);
		try {
			// The password goes through stdin, never an argument. Node's stdin is a socket, which aws cannot open by path, so cat makes it a pipe.
			await run("sh", ["-c", 'cat | aws "$@"', "sh", "ssm", "put-parameter", "--name", name, "--type", "SecureString", "--key-id", key, "--overwrite", "--value", "file:///dev/stdin"], { input });
			sent += 1;
		} catch (error) {
			failed.push(`${name}: ${messageOf(error)}`);
		}
	}
	if (failed.length) throw new AoError("CREDENTIAL_SYNC_INCOMPLETE", `${failed.length} not sent, first ${failed[0]}`);
	return { sent, removed: gone.length };
}

export type CredentialSyncDeps = {
	dataDir: string;
	run: RunTool;
	cloud: CloudRequest;
	vault: Pick<VaultStore, "lastPassAccount" | "syncLastPass" | "workerLogins">;
	/** Told once per launch about each distinct failure. */
	notify: (message: string) => void;
};

/** Returns the sync, which joins one already running. */
export function createCredentialSync(deps: CredentialSyncDeps): () => Promise<void> {
	const file = path.join(deps.dataDir, "credential-sync.json");
	const told = new Set<string>();
	let running: Promise<void> | undefined;
	let refusedAccount: string | undefined;

	const report = (what: string, error: unknown) => {
		const message = `${what} did not sync: ${messageOf(error)}`;
		console.warn(`credential sync: ${message}`);
		if (told.has(message)) return;
		told.add(message);
		deps.notify(message);
	};

	const syncPasswords = async () => {
		const account = await deps.vault.lastPassAccount();
		if (!account) throw new AoError("CREDENTIAL_SYNC_NO_LASTPASS", "add your LastPass login for lastpass.com under Settings, Browser, Saved passwords");
		const home = path.join(deps.dataDir, "lastpass");
		await mkdir(home, { recursive: true, mode: 0o700 });
		const logins = await readLastPass(deps.run, home, account, async (attempt) => {
			// Repeating a refused sign-in every hour would lock the LastPass account.
			if (refusedAccount === account.updatedAt) throw new AoError("CREDENTIAL_SYNC_LASTPASS_REFUSED", "LastPass refused the sign-in. Save the lastpass.com password again to retry");
			await attempt().catch((error: unknown) => {
				if (!/^Unable to/.test(messageOf(error))) refusedAccount = account.updatedAt;
				throw error;
			});
		});
		if (logins.length === 0) throw new AoError("CREDENTIAL_SYNC_LASTPASS_EMPTY", "LastPass returned no logins, so nothing was changed");
		const { saved, skipped } = await deps.vault.syncLastPass(logins);
		console.info(`credential sync: ${saved} LastPass logins saved, ${skipped} left out`);
	};

	const once = async () => {
		let config: Config;
		let changedAt: number;
		try {
			changedAt = (await stat(file)).mtimeMs;
			config = JSON.parse(await readFile(file, "utf8")) as Config;
		} catch (error) {
			if ((error as NodeJS.ErrnoException).code !== "ENOENT") report("Secrets and passwords", error);
			return;
		}
		if (config.secrets?.length) {
			await syncSecrets(deps.run, deps.cloud, config.secrets, changedAt).then(
				(sent) => console.info(`credential sync: ${sent} Cloud secrets sent`),
				(error: unknown) => report("Secrets", error),
			);
		}
		if (config.lastpass) await syncPasswords().catch((error: unknown) => report("Saved passwords", error));
		if (config.workerLogins) {
			await syncWorkerLogins(deps.run, deps.vault, config.workerLogins).then(
				({ sent, removed }) => console.info(`credential sync: ${sent} logins sent for Coder workers, ${removed} removed`),
				(error: unknown) => report("Logins for Coder workers", error),
			);
		}
	};

	return () => (running ??= once().finally(() => { running = undefined; }));
}

export function scheduleCredentialSync(sync: () => Promise<void>): void {
	setTimeout(() => void sync(), FIRST_SYNC_MS).unref();
	setInterval(() => void sync(), SYNC_EVERY_MS).unref();
}
