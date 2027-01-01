// @vitest-environment node
import { mkdtemp, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { VaultStore } from "./browser-vault-store";
import { createCredentialSync, syncSecrets, syncWorkerLogins, type CloudRequest, type RunTool, type SecretRule } from "./credential-sync";

const MASTER = "Master-Horse-9!";
const SIGNED_OUT = "Could not find decryption key. Perhaps you need to login with `lpass login`.";
const flip = (data: Buffer) => Buffer.from(data.map((byte) => byte ^ 0x5a));

describe("syncSecrets", () => {
	it("adds new secrets, sends changed ones again and leaves the rest alone", async () => {
		const rule = (name: string): SecretRule => ({ parameter: `/og/${name}`, name, mode: "proxy", hosts: ["api.example.com"] });
		const parameter = (name: string, modified: string) => ({ Name: `/og/${name}`, Value: `value-of-${name}`, LastModifiedDate: modified });
		const run: RunTool = async () => JSON.stringify({ Parameters: [
			parameter("NEW", "2026-01-01T00:00:00Z"), parameter("ROTATED", "2026-03-01T00:00:00Z"), parameter("SAME", "2026-01-01T00:00:00Z"),
		] });
		const saved = (name: string) => ({ name, updatedAt: "2026-02-01T00:00:00Z", valueUpdatedAt: "2026-02-01T00:00:00Z" });
		const writes: unknown[][] = [];
		const cloud = (async (method: string, route: string, body?: { value: string }, headers?: Record<string, string>) => {
			if (route === "/me") return { organizations: [{ id: "org" }] };
			if (method === "GET") return { secrets: [saved("ROTATED"), saved("SAME"), saved("BY_HAND")], editable: true };
			writes.push([method, route, body?.value, headers?.["If-Match"]]);
			return {};
		}) as CloudRequest;

		await expect(syncSecrets(run, cloud, [rule("NEW"), rule("ROTATED"), rule("SAME"), rule("GONE")], 0)).rejects.toThrow("GONE: /og/GONE is not in AWS");
		expect(writes).toEqual([
			["POST", "/orgs/org/me/secrets", "value-of-NEW", undefined],
			["PUT", "/orgs/org/me/secrets/ROTATED", "value-of-ROTATED", "2026-02-01T00:00:00Z"],
		]);
	});
});

describe("LastPass sync", () => {
	let dir: string;
	let vault: VaultStore;
	let clock = 1_700_000_000_000;
	const notify = vi.fn();
	const syncWith = (run: RunTool) => createCredentialSync({ dataDir: dir, run, cloud: async () => { throw new Error("unused"); }, vault, notify });
	const saveMaster = async (password: string) => {
		const existing = (await vault.list()).find((item) => item.origins.includes("https://lastpass.com"));
		return vault.save({ ...(existing ? { id: existing.id } : {}), origins: ["https://lastpass.com"], username: "me@example.com", password, allowedProjects: [] });
	};
	beforeEach(async () => {
		notify.mockReset();
		dir = await mkdtemp(path.join(os.tmpdir(), "ao-sync-"));
		await writeFile(path.join(dir, "credential-sync.json"), JSON.stringify({ lastpass: true }));
		vault = new VaultStore({ dir: path.join(dir, "vault"), protector: { available: () => true, encrypt: flip, decrypt: flip }, now: () => (clock += 1000) });
	});

	it("signs in, saves web logins, and never exposes the master password", async () => {
		await saveMaster(MASTER);
		await vault.save({ origins: ["https://mine.example.com"], username: "me", password: "by-hand-1", allowedProjects: [] });
		const calls: unknown[] = [];
		let signedIn = false;
		const run: RunTool = async (_file, args, options) => {
			calls.push([args, options?.env]);
			expect(options?.input).toBe(`${MASTER}\n`);
			expect(options?.env).toMatchObject({ LPASS_AGENT_DISABLE: "1" });
			if (args[0] === "login") signedIn = true;
			if (!signedIn) throw new Error(SIGNED_OUT);
			if (args[0] === "ls") return "11 http://bank.example.com/login\n12 http://sn\n13 http://group\n14 https://locked.example.com\n15 https://mine.example.com\n";
			// Entry 14 asks for the master password again.
			if (args.includes("14")) throw new Error("Could not authenticate for protected entry.");
			return JSON.stringify([
				{ id: "11", name: "Bank", url: "http://bank.example.com/login", username: "me", password: "bank-pass-é", note: "private" },
				{ id: "15", name: "Mine", url: "https://mine.example.com", username: "me", password: "other-pass" },
			].filter(({ id }) => args.includes(id))).replace("é", "\\uffffffc3\\uffffffa9");
		};
		await syncWith(run)();

		expect(notify).not.toHaveBeenCalled();
		expect(JSON.stringify(calls)).not.toContain(MASTER);
		expect((await vault.list()).map((item) => item.origins[0])).toEqual(["https://lastpass.com", "https://mine.example.com", "https://bank.example.com"]);
		const read = (itemId: string, pageURL: string) => vault.resolveSecret({ itemId, field: "password", pageURL, projectId: "p" });
		await expect(read("lastpass-11", "https://bank.example.com/login")).resolves.toBe("bank-pass-é");
		const [master, mine] = await vault.list();
		await expect(read(mine.id, "https://mine.example.com/")).resolves.toBe("by-hand-1");
		expect(await vault.candidates("https://lastpass.com/", "p")).toEqual([]);
		await expect(read(master.id, "https://lastpass.com/")).rejects.toThrow(/may not use/);
	});

	it("tries a refused sign-in once until the password is saved again", async () => {
		await saveMaster("wrong-1");
		let signIns = 0;
		const sync = syncWith(async (_file, args) => {
			if (args[0] !== "login") throw new Error(SIGNED_OUT);
			signIns += 1;
			throw new Error("Failed to enter correct password.");
		});
		await sync();
		await sync();
		expect(signIns).toBe(1);
		await saveMaster("wrong-2");
		await sync();
		expect(signIns).toBe(2);
	});

	it("copies changed logins for Coder workers through stdin, without the LastPass or project-only ones", async () => {
		await saveMaster(MASTER);
		await vault.save({ origins: ["https://only.example.com"], username: "me", password: "one-project", allowedProjects: ["proj-a"] });
		const login = (id: string, password: string) => ({ id, name: `Site ${id}`, url: `https://s${id}.example.com:8443`, username: "me", password });
		await vault.syncLastPass([login("1", "new-pass-é"), login("2", "same-pass")]);
		const calls: string[][] = [];
		const inputs: string[] = [];
		const run: RunTool = async (_file, args, options) => {
			calls.push(args);
			if (options?.input) inputs.push(options.input);
			return args.includes("get-parameters-by-path")
				? JSON.stringify([["/lfo/logins/s2.example.com_8443/lastpass-2", "2030-01-01T00:00:00Z"], ["/lfo/logins/old.example.com/lastpass-9", "2030-01-01T00:00:00Z"]])
				: "";
		};
		await expect(syncWorkerLogins(run, vault, "alias/test")).resolves.toEqual({ sent: 1, removed: 1 });
		expect(calls[1]).toEqual(["ssm", "delete-parameters", "--names", "/lfo/logins/old.example.com/lastpass-9"]);
		expect(calls[2]).toContain("/lfo/logins/s1.example.com_8443/lastpass-1");
		expect(JSON.stringify(calls)).not.toContain("new-pass");
		expect(inputs).toHaveLength(1);
		expect(inputs[0]).toMatch(/^[\x20-\x7e]+$/);
		expect(JSON.parse(inputs[0])).toMatchObject({ origin: "https://s1.example.com:8443", username: "me", password: "new-pass-é" });
	});

	it("keeps project limits and deletions made here, and drops logins LastPass no longer has", async () => {
		const login = (id: string, password = "pass-1234") => ({ id, name: `Site ${id}`, url: `https://s${id}.example.com`, username: "me", password });
		await vault.syncLastPass([login("1"), login("2"), login("3")]);
		await vault.save({ id: "lastpass-1", label: "Site 1", origins: ["https://s1.example.com"], username: "me", password: "", allowedProjects: ["proj-a"] });
		await vault.delete("lastpass-2");
		await expect(vault.syncLastPass([login("1", "rotated-1"), login("2")])).resolves.toEqual({ saved: 1, skipped: 1 });
		expect(await vault.list()).toMatchObject([{ id: "lastpass-1", allowedProjects: ["proj-a"] }]);
		await expect(vault.resolveSecret({ itemId: "lastpass-1", field: "password", pageURL: "https://s1.example.com", projectId: "proj-a" })).resolves.toBe("rotated-1");
	});
});
