// Writes client sign-ins into omp's credential store, for omp-signin.cjs.
// Reads {apply: {provider: credential}, remove: {provider: sentinel}} on
// stdin. It resolves omp's own packages from the installed omp, so it writes
// agent.db as `omp auth import` does, encryption included.
import { realpathSync } from "node:fs";
import { dirname } from "node:path";

const input = JSON.parse(await Bun.stdin.text()) as {
	apply: Record<string, Record<string, unknown>>;
	remove: Record<string, string>;
};
const omp = Bun.which("omp");
if (!omp) throw new Error("omp is not installed");
const from = dirname(realpathSync(omp));
const { openLocalAuthCredentialStore } = await import(Bun.resolveSync("@oh-my-pi/pi-ai/auth-broker", from));
const store = await openLocalAuthCredentialStore();
try {
	for (const [provider, credential] of Object.entries(input.apply)) {
		await store.replaceAuthCredentials(provider, [credential]);
	}
	for (const [provider, sentinel] of Object.entries(input.remove)) {
		const stored = store.listAuthCredentials(provider).map((row: { credential: unknown }) => row.credential);
		const kept = stored.filter((credential: unknown) => !JSON.stringify(credential).includes(sentinel));
		if (kept.length !== stored.length) await store.replaceAuthCredentials(provider, kept);
	}
} finally {
	store.close();
}
