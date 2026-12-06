// Cloudflare instances for the federation harness (harness.mjs), and the
// client it drives every server with: connect, sign-in, users, rooms,
// messages and /remote commands. Node 22+ (global WebSocket).
//
// CF_REPO is an apron-server-cloudflare checkout with its dependencies
// installed (npm ci); by default, apron-server-cloudflare beside this one.
// startCF runs `wrangler dev` there for each instance.
import { spawn } from 'node:child_process';
import { createWriteStream, existsSync, mkdirSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

export const CF_REPO = process.env.CF_REPO ?? fileURLToPath(new URL('../../../apron-server-cloudflare', import.meta.url));

/**
 * Starts one Cloudflare instance: `wrangler dev` on 127.0.0.1:<port>, with its
 * own state dir (kept across restarts), APRON_ADMIN_TOKEN, REMOTE_SELF and
 * REMOTE_LINGER_MS. Resolves once it serves. Returns {url, stop(), log}.
 */
export async function startCF({ port, dir, adminToken, lingerMs = 2000, inspectorPort = port + 1000, logFile, extraVars = {} }) {
	if (!existsSync(`${CF_REPO}/node_modules/.bin/wrangler`)) throw new Error(`no apron-server-cloudflare with its dependencies at ${CF_REPO}: set CF_REPO, and run npm ci there`);
	mkdirSync(dir, { recursive: true });
	const self = `ws://127.0.0.1:${port}/ws`;
	// WEBHOOK_SIGNING_KEY: an owner offers its links a webhook (protocol v11, push kind webhook) only with signing keys.
	const vars = { APRON_ADMIN_TOKEN: adminToken, REMOTE_SELF: self, REMOTE_LINGER_MS: String(lingerMs), WEBHOOK_SIGNING_KEY: 'whsk_v/1ovyzPfypW/la3kiXkg1O+TpU4i0vf/oLi1uCCAB0=', ...extraVars };
	const args = ['wrangler', 'dev', '--port', String(port), '--ip', '127.0.0.1', '--persist-to', dir, '--inspector-port', String(inspectorPort),
		...Object.entries(vars).flatMap(([key, value]) => ['--var', `${key}:${value}`])];
	// Without the sandbox's proxy variables: wrangler would send the Worker's fetches (a mirror's link connection, an owner's webhook calls) through the proxy, which does not reach loopback addresses.
	const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(https?|all|no)_proxy$/i.test(key)));
	const child = spawn('npx', args, { cwd: CF_REPO, env: { ...env, NO_COLOR: '1', CI: '1' }, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
	const log = [];
	const out = logFile ? createWriteStream(logFile, { flags: 'a' }) : undefined;
	const onData = (chunk) => { const text = chunk.toString(); log.push(text); out?.write(text); };
	child.stdout.on('data', onData);
	child.stderr.on('data', onData);
	const deadline = Date.now() + 90_000;
	while (!log.join('').includes('Ready on')) {
		if (child.exitCode !== null) throw new Error(`wrangler on ${port} exited: ${log.join('').slice(-2000)}`);
		if (Date.now() > deadline) { stopProcess(child); throw new Error(`wrangler on ${port} did not start`); }
		await sleep(200);
	}
	return {
		port, url: self, dir, child,
		logText: () => log.join(''),
		async stop() { await stopProcess(child); out?.end(); },
	};
}

async function stopProcess(child) {
	if (child.exitCode !== null) return;
	try { process.kill(-child.pid, 'SIGTERM'); } catch { /* gone */ }
	for (let i = 0; i < 50 && child.exitCode === null; i += 1) await sleep(100);
	if (child.exitCode === null) try { process.kill(-child.pid, 'SIGKILL'); } catch { /* gone */ }
	await sleep(300);
}

export const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
let counter = 0;
export const uid = (prefix) => `${prefix}${Date.now().toString(36).slice(-4)}${(counter++).toString(36)}`;

/**
 * Opens a client: frames are queued; `call(method, params)` sends a request and
 * resolves with its reply frame; `waitFor(pred, ms)` resolves with the first
 * frame (queued or new) that matches, and keeps the others.
 */
export async function connect(url) {
	const ws = new WebSocket(url);
	const frames = [];
	const waiters = [];
	ws.onmessage = ({ data }) => {
		const frame = JSON.parse(data);
		frames.push(frame);
		for (const waiter of [...waiters]) if (waiter.match(frame)) { waiters.splice(waiters.indexOf(waiter), 1); frames.splice(frames.indexOf(frame), 1); waiter.resolve(frame); break; }
	};
	await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = () => reject(new Error(`cannot connect to ${url}`)); });
	let n = 0;
	const client = {
		ws, frames, url,
		waitFor(match, ms = 15_000, what = 'frame') {
			const index = frames.findIndex(match);
			if (index >= 0) return Promise.resolve(frames.splice(index, 1)[0]);
			return new Promise((resolve, reject) => {
				const waiter = { match, resolve: (frame) => { clearTimeout(timer); resolve(frame); } };
				const timer = setTimeout(() => { waiters.splice(waiters.indexOf(waiter), 1); reject(new Error(`timeout waiting for ${what} on ${url}`)); }, ms);
				waiters.push(waiter);
			});
		},
		async call(method, params = {}) {
			const id = `c${++n}-${Math.random().toString(36).slice(2, 8)}`;
			ws.send(JSON.stringify({ id, method, params }));
			return client.waitFor((frame) => frame.id === id, 20_000, `reply to ${method}`);
		},
		close() { try { ws.close(); } catch { /* closed */ } },
	};
	await client.waitFor((frame) => frame.method === 'server', 10_000, 'server frame');
	return client;
}

/** A client signed in with the token scheme; throws on refusal. */
export async function signIn(url, token) {
	const client = await connect(url);
	const reply = await client.call('auth', { scheme: 'token', token });
	if (!reply.result) throw new Error(`sign-in refused: ${JSON.stringify(reply.error)}`);
	client.you = reply.result.you;
	return client;
}

export const adminSignIn = (url, adminToken) => signIn(url, adminToken);

/** Runs a command; resolves with {reply, notice: the ~private notice text, if any}. */
export async function command(client, roomId, text) {
	const reply = await client.call('command', { room_id: roomId, body: { text } });
	const index = client.frames.findIndex((frame) => frame.method === 'message' && frame.params?.from?.user_id === '~private' && frame.params.room_id === roomId);
	const notice = index >= 0 ? client.frames.splice(index, 1)[0].params.body.text : undefined;
	return { reply, notice };
}

/** Cloudflare: makes a token user with `/invite-token` (admin), adds them to `rooms`, and signs them in. */
export async function makeUser(admin, userId, rooms = []) {
	const { notice } = await command(admin, 'general', `/invite-token ${userId}`);
	const token = notice?.match(/```\n(apron_invite_[A-Za-z0-9_-]+)\n```/)?.[1];
	if (!token) throw new Error(`no token for ${userId}: ${notice}`);
	for (const roomId of rooms) {
		const added = await admin.call('room_join', { room_id: roomId, user_id: userId });
		if (added.error) throw new Error(`cannot add ${userId} to ${roomId}: ${JSON.stringify(added.error)}`);
	}
	const client = await signIn(admin.url, token);
	client.token = token;
	return client;
}

/** A new room: private by default, else a top-level room (admins and mods). */
export async function makeRoom(admin, { private: isPrivate = true, title } = {}) {
	const reply = await admin.call('room_set', isPrivate ? { private: true, ...(title ? { title } : {}) } : { title: title ?? uid('room') });
	if (!reply.result?.room_id) throw new Error(`room_set failed: ${JSON.stringify(reply.error)}`);
	return reply.result.room_id;
}

export async function post(client, roomId, text, extra = {}) {
	const reply = await client.call('message', { room_id: roomId, body: { text, ...(extra.mentions ? { mentions: extra.mentions } : {}) }, ...(extra.reply_to ? { reply_to: { message_id: extra.reply_to } } : {}) });
	if (!reply.result) throw new Error(`post failed: ${JSON.stringify(reply.error)}`);
	return reply.result.message_id;
}
export async function edit(client, roomId, messageId, text, extra = {}) {
	const reply = await client.call('message', { message_id: messageId, room_id: roomId, body: { text, ...(extra.mentions ? { mentions: extra.mentions } : {}) }, ...(extra.reply_to ? { reply_to: { message_id: extra.reply_to } } : {}) });
	if (!reply.result) throw new Error(`edit failed: ${JSON.stringify(reply.error)}`);
	return reply.result.message_id;
}
export async function remove(client, roomId, messageId) {
	const reply = await client.call('message', { message_id: messageId, room_id: roomId, deleted: true });
	if (!reply.result) throw new Error(`delete failed: ${JSON.stringify(reply.error)}`);
}
export async function react(client, messageId, emojis) {
	const reply = await client.call('reactions', { message_id: messageId, emojis });
	if (reply.error) throw new Error(`reactions failed: ${JSON.stringify(reply.error)}`);
}
export async function rename(client, name) {
	const reply = await client.call('me', { name });
	if (!reply.result) throw new Error(`me failed: ${JSON.stringify(reply.error)}`);
}

/** `/remote invite <address>` in a room: the invite link from the notice's code span. */
export async function remoteInvite(admin, roomId, address) {
	const { reply, notice } = await command(admin, roomId, `/remote invite ${address}`);
	const invite = notice?.match(/`(https:\/\/link\.apron\.chat\/#[^`\s]+)`/)?.[1];
	if (!invite) throw new Error(`no invite: ${JSON.stringify(reply)} ${notice}`);
	return invite;
}
