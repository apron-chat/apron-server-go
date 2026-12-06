// aprond instances for the federation harness (harness.mjs), with the
// client shape of cf.mjs, which works against either server.
//
// APROND names the aprond binary; without it, `go build` of ./cmd/aprond in
// this checkout writes one into the instance's dir. APROND_LOG, set to
// anything, echoes each instance's log to stderr.
//
// --remote.self <address> turns federation on, and --remote.linger lets a
// mirror sleep between writes, woken by the owner's webhook.
// --admin-token-file makes the account `admin` and writes a service token for
// it at start. Other users are guests with a requested user_id.
import { spawn, execFileSync } from 'node:child_process';
import { createWriteStream, existsSync, mkdirSync, readFileSync, rmSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { join } from 'node:path';
import { connect } from './cf.mjs';

const repo = fileURLToPath(new URL('../..', import.meta.url));

function binary(dir) {
	if (process.env.APROND) return process.env.APROND;
	const out = join(dir, 'aprond');
	if (!existsSync(out)) execFileSync('go', ['build', '-o', out, './cmd/aprond'], { cwd: repo, stdio: 'inherit' });
	return out;
}

/**
 * Starts aprond on 127.0.0.1:<port> with its state in dir, kept across
 * restarts. Resolves once it serves, with {port, url, dir, adminToken, stop()}.
 */
export async function startGo({ port, dir, lingerMs = 2000, self, federation = true, logFile }) {
	mkdirSync(dir, { recursive: true });
	const url = self ?? `ws://127.0.0.1:${port}/ws`;
	const tokenFile = join(dir, 'admin-token');
	rmSync(tokenFile, { force: true });
	const args = ['--addr', `127.0.0.1:${port}`, '--store', `sqlite:${join(dir, 'a.db')}`, '--upload.dir', join(dir, 'uploads'),
		...(federation ? ['--remote.self', url, '--remote.linger', `${lingerMs}ms`] : []), '--admin-token-file', tokenFile];
	const proc = spawn(binary(dir), args, { stdio: ['ignore', 'pipe', 'pipe'] });
	const log = [];
	const out = logFile ? createWriteStream(logFile, { flags: 'a' }) : undefined;
	const onData = (chunk) => { log.push(chunk.toString()); out?.write(chunk); if (process.env.APROND_LOG) process.stderr.write(`[${port}] ${chunk}`); };
	proc.stdout.on('data', onData);
	proc.stderr.on('data', onData);
	const exited = new Promise((resolve) => proc.on('exit', resolve));
	for (let i = 0; ; i++) {
		if (existsSync(tokenFile) && log.join('').includes('listening')) break;
		if (proc.exitCode !== null) throw new Error(`aprond on ${port} exited: ${log.join('')}`);
		if (i > 600) throw new Error(`aprond on ${port} did not start`);
		await new Promise((resolve) => setTimeout(resolve, 50));
	}
	return {
		port, url, dir,
		adminToken: readFileSync(tokenFile, 'utf8').trim(),
		async stop() {
			if (proc.exitCode === null) proc.kill('SIGTERM');
			await Promise.race([exited, new Promise((resolve) => setTimeout(resolve, 10_000))]);
			if (proc.exitCode === null) proc.kill('SIGKILL');
			out?.end();
		},
	};
}

/** Signs in a guest with this user_id on the admin's server, and has the admin add it to rooms. */
export async function makeUser(admin, userId, rooms = []) {
	const client = await connect(admin.url);
	const reply = await client.call('auth', { scheme: 'guest', user_id: userId, name: userId[0].toUpperCase() + userId.slice(1) });
	if (!reply.result || reply.result.you.user_id !== userId) throw new Error(`guest ${userId}: ${JSON.stringify(reply)}`);
	client.you = reply.result.you;
	for (const roomId of rooms) {
		const added = await admin.call('room_join', { room_id: roomId, user_id: userId });
		if (added.error) throw new Error(`cannot add ${userId} to ${roomId}: ${JSON.stringify(added.error)}`);
	}
	return client;
}
