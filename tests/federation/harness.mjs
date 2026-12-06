// Trusted federation across servers, any mix of Go and Cloudflare: A owns
// the rooms, B mirrors them, and C is a second mirror. See README.md.
//
//   A_KIND=go|cf B_KIND=go|cf C_KIND=go|cf node harness.mjs
//
// Ports: Go 8081/8082/8083, Cloudflare 8787/8788/8789, and a relay in front
// of A on 8181 (Go) or 8887 (Cloudflare). Each server's state and log go
// under OUT (default ./out/<A>-<B>-<C>), which is emptied at start.
import { mkdirSync, rmSync } from 'node:fs';
import { createServer, request as httpRequest } from 'node:http';
import { crc32, deflateSync } from 'node:zlib';
import { WebSocketServer, WebSocket as UpstreamSocket } from 'ws';
import * as cf from './cf.mjs';
import * as go from './go.mjs';

const { sleep, uid } = cf;
const TOKEN = 'hosted-admin-token-0123456789abcdef';
const KIND = { A: process.env.A_KIND ?? 'go', B: process.env.B_KIND ?? 'go', C: process.env.C_KIND ?? '' };
const OUT = process.env.OUT ?? new URL(`out/${KIND.A}-${KIND.B}-${KIND.C || 'none'}`, import.meta.url).pathname;
const PORT = { A: { go: 8081, cf: 8787 }, B: { go: 8082, cf: 8788 }, C: { go: 8083, cf: 8789 } };
const LINGER = 2000;

const results = [];
const check = (name, ok, detail = "") => { results.push({ name, ok }); console.log(`${ok ? "PASS" : "FAIL"} ${name}${detail ? ` — ${String(detail).slice(0, ok ? 800 : 2000)}` : ""}`); };
async function step(name, fn) { try { check(name, true, (await fn()) ?? ''); } catch (error) { check(name, false, error.message); } }

// ---- servers ----

/**
 * A WebSocket relay in front of the owner A, at A's address (REMOTE_SELF):
 * mirrors dial A through it, so the harness sees each link connection open
 * and close without reading any server's log. A connection is tagged with
 * the token of its `auth` request, so a mirror's connections are those
 * signed in with a token of an invite given to it.
 */
const WATCH_PORT = { go: 8181, cf: 8887 };
const sessions = [];
function watch(listenPort, targetPort) {
	const relay = createServer((request, response) => { response.writeHead(404); response.end(); });
	const sockets = new WebSocketServer({ noServer: true });
	relay.on('upgrade', (request, socket, head) => sockets.handleUpgrade(request, socket, head, (client) => {
		const session = { token: undefined, opened: Date.now(), closed: undefined };
		sessions.push(session);
		const headers = {};
		for (const [key, value] of Object.entries(request.headers)) if (!/^(host|connection|upgrade|sec-websocket-.*)$/i.test(key)) headers[key] = value;
		const upstream = new UpstreamSocket(`ws://127.0.0.1:${targetPort}${request.url}`, { headers });
		const pending = [];
		const end = () => { session.closed ??= Date.now(); try { client.close(); } catch {} try { upstream.close(); } catch {} };
		client.on('message', (data, binary) => {
			if (session.token === undefined && !binary) {
				try { const frame = JSON.parse(String(data)); if (frame.method === 'auth' && frame.params?.scheme === 'token') session.token = frame.params.token; } catch {}
			}
			if (upstream.readyState === UpstreamSocket.OPEN) upstream.send(data, { binary }); else pending.push([data, binary]);
		});
		upstream.on('open', () => { for (const [data, binary] of pending.splice(0)) upstream.send(data, { binary }); });
		upstream.on('message', (data, binary) => { if (client.readyState === client.OPEN) client.send(data, { binary }); });
		client.on('close', end);
		upstream.on('close', end);
		client.on('error', end);
		upstream.on('error', end);
	}));
	return new Promise((resolve) => relay.listen(listenPort, '127.0.0.1', () => resolve(relay)));
}
/** The link connections into A of the mirror that holds `tokens`. */
const linkSessions = (tokens) => sessions.filter((session) => session.token !== undefined && tokens.has(session.token));
let relayA;

async function startServer(side, { federation = true } = {}) {
	const kind = KIND[side];
	const port = PORT[side][kind];
	const dir = `${OUT}/${side.toLowerCase()}`;
	const logFile = `${OUT}/${side.toLowerCase()}.log`;
	// A is dialed through the relay: its address is the relay's.
	const self = side === 'A' ? `ws://127.0.0.1:${WATCH_PORT[kind]}/ws` : undefined;
	if (self && !relayA) relayA = await watch(WATCH_PORT[kind], port);
	// Uploads and live text on, as aprond has them (--upload.dir): a Cloudflare server needs its public and media origins and a signing key.
	const media = { PUBLIC_ORIGIN: `http://127.0.0.1:${port}`, MEDIA_ORIGIN: `http://127.0.0.1:${port}`, UPLOAD_SIGNING_KEY: 'hosted-upload-signing-key-0123456789abcdef' };
	const server = kind === 'go'
		? await go.startGo({ port, dir, lingerMs: LINGER, federation, self, logFile })
		: await cf.startCF({ port, dir, adminToken: TOKEN, lingerMs: LINGER, logFile, extraVars: { ...media, ...(federation ? (self ? { REMOTE_SELF: self } : {}) : { REMOTE_SELF: '' }) } });
	if (self) server.url = self;
	server.kind = kind;
	server.side = side;
	server.adminToken ??= TOKEN;
	return server;
}
const authority = (server) => new URL(server.url.replace(/^ws/, 'http')).host;
const admin = async (server) => { const c = await cf.adminSignIn(server.url, server.adminToken); c.kind = server.kind; c.url = server.url; return c; };
const user = (adminClient, id, rooms) => (adminClient.kind === 'go' ? go.makeUser(adminClient, id, rooms) : cf.makeUser(adminClient, id, rooms));

async function inHistory(client, roomId, match, ms = 20_000, what = 'message') {
	const deadline = Date.now() + ms;
	for (;;) {
		const page = await client.call('history', { room_id: roomId, limit: 200 });
		const found = (page.result?.messages ?? []).find(match);
		if (found) return found;
		if (Date.now() > deadline) throw new Error(`no ${what} in ${roomId}: ${JSON.stringify(page.error ?? (page.result?.messages ?? []).map((m) => m.body?.text ?? (m.deleted ? '(deleted)' : '')))}`);
		await sleep(300);
	}
}
async function reactionsIn(client, roomId, messageId) {
	const page = await client.call('history', { room_id: roomId, limit: 200 });
	const sets = new Map();
	for (const record of page.result?.reactions ?? []) {
		if (record.message_id !== messageId) continue;
		for (const set of record.reactions) sets.set(set.from.user_id, set.emojis);
	}
	return sets;
}
async function threadUnder(client, parent, title, ms = 20_000) {
	const deadline = Date.now() + ms;
	for (;;) {
		const listed = await listRooms(client, { parent_room_id: parent });
		const found = [...(listed.joined ?? []), ...(listed.not_joined ?? [])].find((room) => room.title === title);
		if (found) return found;
		if (Date.now() > deadline) throw new Error(`no thread ${JSON.stringify(title)} under ${parent}`);
		await sleep(500);
	}
}
async function roomRecord(client, roomId) {
	const listed = await listRooms(client, { room_id: roomId });
	return [...(listed.joined ?? []), ...(listed.not_joined ?? [])][0];
}
/** The tokens of the invites each mirror was given: its link connections into A sign in with one. */
const linkTokens = { B: new Set(), C: new Set() };
async function invite(ownerAdmin, roomId, mirror) {
	const link = await cf.remoteInvite(ownerAdmin, roomId, mirror.url);
	const token = new URLSearchParams(link.split('#')[1]).get('token');
	if (mirror.side) linkTokens[mirror.side].add(token);
	return link;
}
/** room_list, waiting out a throttle (a Cloudflare server lists rooms 6 times a minute a user). */
async function listRooms(client, params) {
	let reply = await client.call('room_list', params);
	for (let tries = 0; reply.error?.data?.retry_after !== undefined && tries < 5; tries += 1) {
		await sleep(reply.error.data.retry_after * 1000);
		reply = await client.call('room_list', params);
	}
	if (reply.error) throw new Error(`room_list ${JSON.stringify(params)}: ${JSON.stringify(reply.error)}`);
	return reply.result ?? {};
}
const sameAddress = (x, y) => typeof x === 'string' && typeof y === 'string' && x.replace(/^[a-z]+:\/\/[^/?#]+/i, (m) => m.toLowerCase()) === y.replace(/^[a-z]+:\/\/[^/?#]+/i, (m) => m.toLowerCase());
/**
 * `/remote connect` in `general`, then the mirror room it made: the joined
 * room whose `ext.remote` names the invite's server and room.
 */
async function mirrorConnect(mirrorAdmin, inviteLink) {
	const keys = new URLSearchParams(inviteLink.split('#')[1]);
	const matching = async () => (await listRooms(mirrorAdmin, { filter: 'joined' })).joined?.filter((candidate) =>
		candidate.parent_room_id === undefined && candidate.ext?.remote?.room_id === keys.get('room') && sameAddress(candidate.ext.remote.server, keys.get('server'))) ?? [];
	// One made by an earlier connect, before the owner removed the link, is not this one.
	const before = new Set((await matching()).map((room) => room.room_id));
	const { reply, notice } = await cf.command(mirrorAdmin, 'general', `/remote connect ${inviteLink}`);
	if (reply.error) throw new Error(`connect: ${JSON.stringify(reply.error)}`);
	const deadline = Date.now() + 10_000;
	for (;;) {
		const room = (await matching()).find((candidate) => !before.has(candidate.room_id));
		if (room) return room.room_id;
		if (Date.now() > deadline) throw new Error(`no mirror room of ${keys.get('room')}: ${notice}`);
		await sleep(500);
	}
}
/** cf.post, waiting out a posting limit (a server's `retry_after`), so a busy test user is not a failure. */
async function post(client, roomId, text, extra) {
	for (let tries = 0; ; tries += 1) {
		try {
			return await cf.post(client, roomId, text, extra);
		} catch (error) {
			const wait = /"retry_after":(\d+(?:\.\d+)?)/.exec(error.message)?.[1];
			if (wait === undefined || tries >= 5) throw error;
			await sleep(Number(wait) * 1000 + 200);
		}
	}
}
async function write(client, method, params) {
	const reply = await client.call(method, params);
	if (reply.error) throw new Error(`${method}: ${JSON.stringify(reply.error)}`);
	return reply.result;
}

// ---- embeds ----

/** A real PNG of width × height (RGB, 8 bits), for an upload. */
function png(width, height) {
	const chunk = (type, data) => {
		const typed = Buffer.concat([Buffer.from(type, 'latin1'), data]);
		const length = Buffer.alloc(4); length.writeUInt32BE(data.length);
		const crc = Buffer.alloc(4); crc.writeUInt32BE(crc32(typed));
		return Buffer.concat([length, typed, crc]);
	};
	const header = Buffer.alloc(13);
	header.writeUInt32BE(width, 0); header.writeUInt32BE(height, 4); header[8] = 8; header[9] = 2;
	const stride = width * 3 + 1;
	const rows = Buffer.alloc(stride * height);
	for (let y = 0; y < height; y += 1) for (let x = 0; x < width; x += 1) rows.set([60 * x, 80 * y, 200], y * stride + 1 + x * 3);
	return Buffer.concat([Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]), chunk('IHDR', header), chunk('IDAT', deflateSync(rows)), chunk('IEND', Buffer.alloc(0))]);
}
/**
 * An HTTP PUT to a write URL (PROTOCOL §4.8.3): `parts` in order, with
 * `between` awaited after the first (a live text's writer still writing).
 * A URL at the relay in front of A goes to A itself: the relay carries
 * WebSockets only. Resolves with {status, text}.
 */
function httpPut(url, parts, { contentType, between } = {}) {
	const target = new URL(url);
	if (KIND.A && Number(target.port) === WATCH_PORT[KIND.A]) target.port = String(PORT.A[KIND.A]);
	return new Promise((resolve, reject) => {
		const headers = { ...(contentType ? { 'content-type': contentType } : {}), ...(parts.length === 1 ? { 'content-length': parts[0].length } : {}) };
		const request = httpRequest(target, { method: 'PUT', headers }, (response) => {
			let text = '';
			response.on('data', (data) => { text += data; });
			response.on('end', () => resolve({ status: response.statusCode, text }));
		});
		request.on('error', reject);
		(async () => {
			for (let index = 0; index < parts.length; index += 1) {
				request.write(parts[index]);
				if (index === 0 && between) await between();
			}
			request.end();
		})().catch(reject);
	});
}
/** A server's capabilities, from the server frame of a fresh connection. */
async function capabilities(url) {
	const ws = new WebSocket(url);
	const frame = await new Promise((resolve, reject) => { ws.onmessage = ({ data }) => resolve(JSON.parse(data)); ws.onerror = reject; });
	ws.close();
	return frame.params?.capabilities ?? [];
}
const canon = (value) => (Array.isArray(value) ? value.map(canon) : value && typeof value === 'object' ? Object.fromEntries(Object.keys(value).sort().map((key) => [key, canon(value[key])])) : value);
const without = (object, ...keys) => Object.fromEntries(Object.entries(object).filter(([key]) => !keys.includes(key)));
const sameJSON = (x, y) => JSON.stringify(canon(x)) === JSON.stringify(canon(y));
/** Whether an embed is complete as a copy carries it: no upload without url, no append, no terminal without output. */
const complete = (embed) => (embed.kind === 'upload' ? typeof embed.url === 'string' : embed.kind === 'append' ? false : embed.kind === 'terminal' ? typeof embed.output === 'string' : true);
/** The latest snapshot (a page is oldest first) of the message `match` picks, once `ready` accepts it. */
async function latest(client, roomId, match, ready, ms = 20_000, what = 'snapshot') {
	const deadline = Date.now() + ms;
	for (;;) {
		const page = await client.call('history', { room_id: roomId, limit: 200 });
		const all = (page.result?.messages ?? []).filter(match);
		const last = all[all.length - 1];
		if (last && ready(last)) return last;
		if (Date.now() > deadline) throw new Error(`no ${what} in ${roomId}: latest ${JSON.stringify(last?.body ?? page.error ?? null)}`);
		await sleep(300);
	}
}
/** Every snapshot of a message a client has seen: in its history page and in its live frames. */
async function seenSnapshots(client, roomId, match) {
	const page = await client.call('history', { room_id: roomId, limit: 200 });
	const live = client.frames.filter((frame) => frame.method === 'message' && frame.params?.room_id === roomId && match(frame.params)).map((frame) => frame.params);
	return [...(page.result?.messages ?? []).filter(match), ...live];
}
/**
 * A copy against the owner's snapshot, as the recipe has it: the owner's
 * text, and each of the owner's embeds in order, as the owner has it
 * but for its embed_id (and any write_url), with an embed_id of the
 * copy's own, one per embed. Returns the copy's embed_ids.
 */
function checkCopy(side, copy, owner) {
	if (copy.body?.text !== owner.body.text) throw new Error(`${side}: text ${JSON.stringify(copy.body?.text)} ≠ the owner's ${JSON.stringify(owner.body.text)}`);
	const mine = copy.body.embeds ?? [], theirs = owner.body.embeds ?? [];
	if (mine.length !== theirs.length) throw new Error(`${side}: ${mine.length} embeds, the owner's ${theirs.length}: ${JSON.stringify(mine)} vs ${JSON.stringify(theirs)}`);
	theirs.forEach((embed, index) => {
		const want = without(embed, 'embed_id', 'write_url'), got = without(mine[index], 'embed_id');
		if (!sameJSON(want, got)) throw new Error(`${side}: embed ${index} ${JSON.stringify(canon(got))} ≠ the owner's ${JSON.stringify(canon(want))}`);
	});
	const ids = mine.map((embed) => embed.embed_id);
	if (ids.some((id) => typeof id !== 'string' || !id) || new Set(ids).size !== ids.length) throw new Error(`${side}: embed_ids ${JSON.stringify(ids)}`);
	return ids;
}

// ---- the run ----

rmSync(OUT, { recursive: true, force: true });
mkdirSync(OUT, { recursive: true });
console.log(`A=${KIND.A} B=${KIND.B}${KIND.C ? ` C=${KIND.C}` : ''}`);
let A = await startServer('A');
let B = await startServer('B');
let C;
let mirrorC;
try {
	let adminA = await admin(A);
	let adminB = await admin(B);
	const ownerA = authority(A), mirrorB = authority(B);
	const p = await cf.makeRoom(adminA, { private: true, title: 'Secret ops' });
	const r = await cf.makeRoom(adminA, { private: false, title: 'Ops' });
	let alice = await user(adminA, uid('alice'), [p, r]);
	const aliceId = alice.you.user_id;
	let mp, mr, bob, bobId;
	let aliceMsg, aliceCopy, bobMsg, bobOnA;
	await write(adminA, 'room_set', { room_id: p, title: 'Secret ops', description: 'Where the secret ops happen' }); // title too: a Cloudflare owner replaces the fields
	// A thread that exists before the invite.
	const early = (await write(adminA, 'room_set', { parent_room_id: r, title: 'Early thread', private: false })).room_id;

	await step('invite + connect: a private owner room → a private mirror room', async () => {
		mp = await mirrorConnect(adminB, await invite(adminA, p, B));
		mr = await mirrorConnect(adminB, await invite(adminA, r, B));
		bob = await user(adminB, uid('bob'), [mp, mr]);
		bobId = bob.you.user_id;
		const room = await roomRecord(adminB, mp);
		if (!room?.private || room.title !== 'Secret ops' || room.ext?.remote?.room_id !== p || room.ext.remote.server !== A.url) throw new Error(JSON.stringify(room));
		return `${mp} (private), ${mr}`;
	});
	// ---- memberships and visibility ----
	const memberIds = async (client, roomId) => {
		// A Cloudflare server lists rooms 6 times a minute a user: a throttled listing waits, never reads as empty.
		let reply = await client.call('room_list', { room_id: roomId, members: true });
		for (let tries = 0; reply.error?.data?.retry_after !== undefined && tries < 5; tries += 1) {
			await sleep(reply.error.data.retry_after * 1000);
			reply = await client.call('room_list', { room_id: roomId, members: true });
		}
		if (reply.error) throw new Error(`room_list ${roomId}: ${JSON.stringify(reply.error)}`);
		const listed = reply.result ?? {};
		const room = [...(listed.joined ?? []), ...(listed.not_joined ?? [])][0] ?? {};
		const users = new Map((listed.users ?? []).map((u) => [u.user_id, u]));
		const isLink = (u) => u?.ext?.remote?.server && !u.ext.remote.user_id;
		return (room.members ?? []).map((m) => m.user_id).filter((id) => !isLink(users.get(id)));
	};
	const onMirror = (ownerId) => (ownerId.endsWith(`@${mirrorB}`) ? ownerId.slice(0, -`@${mirrorB}`.length) : `${ownerId}@${ownerA}`);
	const joinedIn = async (client, roomId, userId, joined, ms = 20_000) => {
		const deadline = Date.now() + ms;
		for (;;) {
			const page = await client.call('history', { room_id: roomId, limit: 300 });
			if ((page.result?.memberships ?? []).some((record) => record.members.some((m) => m.user?.user_id === userId && m.joined === joined))) return;
			if (Date.now() > deadline) throw new Error(`no ${joined ? 'join' : 'leave'} of ${userId} in ${roomId}`);
			await sleep(300);
		}
	};
	await step('member lists match on both sides', async () => {
		const deadline = Date.now() + 20_000;
		for (;;) {
			const owner = (await memberIds(adminA, p)).map(onMirror).sort();
			const mirror = (await memberIds(adminB, mp)).sort();
			if (JSON.stringify(owner) === JSON.stringify(mirror)) return `${mirror.length} members: ${mirror.join(', ')}`;
			if (Date.now() > deadline) throw new Error(`owner ${JSON.stringify(owner)} ≠ mirror ${JSON.stringify(mirror)}`);
			await sleep(500);
		}
	});
	let dave, erin;
	await step('a new member on each side shows a join on the other', async () => {
		dave = await user(adminA, uid('dave'), [p]);
		erin = await user(adminB, uid('erin'), [mp]);
		await joinedIn(adminB, mp, `${dave.you.user_id}@${ownerA}`, true);
		await joinedIn(adminA, p, `${erin.you.user_id}@${mirrorB}`, true);
	});
	await step('a leave on each side shows on the other', async () => {
		await write(dave, 'room_leave', { room_id: p });
		await write(erin, 'room_leave', { room_id: mp });
		await joinedIn(adminB, mp, `${dave.you.user_id}@${ownerA}`, false);
		await joinedIn(adminA, p, `${erin.you.user_id}@${mirrorB}`, false);
	});
	await step('the mirror room starts with the owner\'s title and description', async () => {
		const room = await roomRecord(adminB, mp);
		if (room?.title !== 'Secret ops' || room.description !== 'Where the secret ops happen') throw new Error(JSON.stringify(room));
		return room.description;
	});
	await step('a thread made on the owner before the invite is mirrored', async () => {
		const local = await threadUnder(bob, mr, 'Early thread');
		const id = await post(alice, early, 'in the early thread');
		const copy = await inHistory(bob, local.room_id, (m) => m.ext?.remote?.message_id === id);
		return `${early} → ${local.room_id} (${copy.message_id})`;
	});
	await step('a public owner room gives a public mirror room', async () => {
		const room = await roomRecord(adminB, mr);
		if (room?.private) throw new Error(JSON.stringify(room));
		return `private: ${room?.private ?? false}`;
	});
	await step('owner message → mirror copy with ext.remote', async () => {
		aliceMsg = await post(alice, p, 'hello from the owner');
		const copy = await inHistory(bob, mp, (m) => m.body?.text === 'hello from the owner');
		aliceCopy = copy.message_id;
		const remote = copy.ext?.remote;
		if (copy.from.user_id !== `${aliceId}@${ownerA}` || remote?.server !== A.url || remote.room_id !== p || remote.message_id !== aliceMsg) throw new Error(JSON.stringify(copy));
		return copy.from.user_id;
	});
	await step('mirror user message: the owner has it from the remote user; the mirror answers with its copy', async () => {
		const mention = `${aliceId}@${ownerA}`;
		bobMsg = await post(bob, mp, `thanks @${mention}`, { reply_to: aliceCopy, mentions: [mention] });
		const mine = await inHistory(bob, mp, (m) => m.message_id === bobMsg, 5_000, 'the copy the result names');
		if (mine.from.user_id !== bobId || mine.reply_to?.message_id !== aliceCopy) throw new Error(`mirror copy ${JSON.stringify(mine)}`);
		const onA = await inHistory(alice, p, (m) => m.from?.user_id === `${bobId}@${mirrorB}`);
		bobOnA = onA.message_id;
		if (onA.reply_to?.message_id !== aliceMsg || onA.body.text !== `thanks @${mention}` || JSON.stringify(onA.body.mentions) !== JSON.stringify([aliceId])) throw new Error(JSON.stringify(onA));
		return `mirror ${bobMsg}, owner ${bobOnA}`;
	});
	await step('a mirror user mentions a mirror user the owner has not seen: the owner\'s mentions get its remote user ID, the text stays', async () => {
		// Hank is in no mirror room, and has written nothing to the owner.
		const hank = await user(adminB, uid('hank'), []);
		const hankId = hank.you.user_id;
		const want = `${hankId}@${mirrorB}`;
		const id = await post(bob, mp, `ask @${hankId}`, { mentions: [hankId] });
		const mine = await inHistory(bob, mp, (m) => m.message_id === id);
		if (JSON.stringify(mine.body.mentions) !== JSON.stringify([hankId]) || mine.body.text !== `ask @${hankId}`) throw new Error(`mirror copy ${JSON.stringify(mine.body)}`);
		const onA = await inHistory(alice, p, (m) => m.message_id === mine.ext?.remote?.message_id);
		if (JSON.stringify(onA.body.mentions) !== JSON.stringify([want]) || onA.body.text !== `ask @${hankId}`) throw new Error(`owner ${JSON.stringify(onA.body)}`);
		return onA.body.text;
	});
	await step('replies and mentions from the owner map to the mirror user, the text stays', async () => {
		const mention = `${bobId}@${mirrorB}`;
		const id = await post(alice, p, `@${mention} welcome`, { reply_to: bobOnA, mentions: [mention] });
		const copy = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id);
		if (copy.reply_to?.message_id !== bobMsg || copy.body.text !== `@${mention} welcome` || JSON.stringify(copy.body.mentions) !== JSON.stringify([bobId])) throw new Error(JSON.stringify(copy));
	});
	await step('an owner message mentioning users not seen yet maps its mentions by their form, the text stays', async () => {
		const third = 'zed@c.example', own = `quinn@${mirrorB}`, plain = uid('nobody');
		const id = await post(alice, p, `@${third} @${own} @${plain} hi`, { mentions: [third, own, plain] });
		const copy = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id);
		const want = [third, 'quinn', `${plain}@${ownerA}`];
		if (JSON.stringify(copy.body.mentions) !== JSON.stringify(want) || copy.body.text !== `@${third} @${own} @${plain} hi`) throw new Error(JSON.stringify(copy.body));
		return copy.body.text;
	});
	await step('an A.4 link without server in an owner message stays as written in the copy', async () => {
		const text = `see apron:?room=${p}&message=${aliceMsg} and https://link.apron.chat/#server=${B.url}&room=x`;
		const id = await post(alice, p, text);
		const copy = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id);
		if (copy.body.text !== text) throw new Error(copy.body.text);
		return copy.body.text;
	});
	await step('A.4 links in and out of code in a Markdown owner message stay as written', async () => {
		const text = `\`apron:?room=${p}\` and\n\`\`\`\napron:?room=${r}\n\`\`\`\nthen apron:?room=${p}`;
		const id = (await write(alice, 'message', { room_id: p, body: { text, format: 'markdown' } })).message_id;
		const copy = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id);
		if (copy.body.text !== text || copy.body.format !== 'markdown') throw new Error(JSON.stringify(copy.body.text));
		return JSON.stringify(copy.body.text);
	});
	await step('an owner\'s restore of a deleted message reaches the copy', async () => {
		const id = await post(alice, p, 'to be restored');
		const copy = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id);
		await cf.remove(alice, p, id);
		await inHistory(bob, mp, (m) => m.message_id === copy.message_id && m.deleted === true);
		const restored = await alice.call('message', { room_id: p, message_id: id, body: { text: 'restored' } });
		if (restored.error) return `n/a: the owner refuses a restore (${restored.error.code}: ${restored.error.message})`;
		await inHistory(bob, mp, (m) => m.message_id === copy.message_id && m.body?.text === 'restored');
		return copy.message_id;
	});
	await step('edits by the author on each side', async () => {
		await cf.edit(bob, mp, bobMsg, 'thanks (edited)');
		await inHistory(alice, p, (m) => m.message_id === bobOnA && m.body?.text === 'thanks (edited)');
		await inHistory(bob, mp, (m) => m.message_id === bobMsg && m.body?.text === 'thanks (edited)');
		await cf.edit(alice, p, aliceMsg, 'hello (edited)');
		await inHistory(bob, mp, (m) => m.message_id === aliceCopy && m.body?.text === 'hello (edited)');
	});
	await step('reactions both ways', async () => {
		await cf.react(bob, aliceCopy, ['👍']);
		await cf.react(alice, bobOnA, ['🎉']);
		const deadline = Date.now() + 20_000;
		for (;;) {
			const onA = await reactionsIn(alice, p, aliceMsg);
			const onB = await reactionsIn(bob, mp, bobMsg);
			if (onA.get(`${bobId}@${mirrorB}`)?.[0] === '👍' && onB.get(`${aliceId}@${ownerA}`)?.[0] === '🎉' && onB.size >= 1) return;
			if (Date.now() > deadline) throw new Error(`owner ${JSON.stringify([...onA])}, mirror ${JSON.stringify([...onB])}`);
			await sleep(300);
		}
	});
	await step('a delete by the owner\'s admin sticks on the mirror', async () => {
		await write(adminA, 'message', { room_id: p, message_id: bobOnA, deleted: true });
		await inHistory(bob, mp, (m) => m.message_id === bobMsg && m.deleted === true);
	});
	let ownerThread, mirrorThread, bobThread, bobThreadOnA;
	await step('a thread made on the owner appears on the mirror (public room)', async () => {
		ownerThread = (await write(alice, 'room_set', { parent_room_id: r, title: 'Owner thread', private: false })).room_id;
		await post(alice, ownerThread, 'in the owner thread');
		mirrorThread = (await threadUnder(bob, mr, 'Owner thread')).room_id;
		await inHistory(bob, mirrorThread, (m) => m.body?.text === 'in the owner thread');
		// Its first members come from the owner's room_update: the creator joined before the link.
		const members = await memberIds(adminB, mirrorThread);
		if (!members.includes(`${aliceId}@${ownerA}`)) throw new Error(`mirror thread members ${JSON.stringify(members)}`);
		return `${ownerThread} → ${mirrorThread}`;
	});
	await step('each owner thread record sets the mirror thread\'s title and description; the mirror room keeps its own', async () => {
		await write(adminA, 'room_set', { room_id: ownerThread, title: 'Owner thread v2', description: 'What the thread is for' });
		const deadline = Date.now() + 20_000;
		for (;;) {
			const room = await roomRecord(bob, mirrorThread);
			if (room?.title === 'Owner thread v2' && room.description === 'What the thread is for') break;
			if (Date.now() > deadline) throw new Error(`mirror thread ${JSON.stringify(room)}`);
			await sleep(500);
		}
		// The owner's room record changes too: the mirror room keeps its title and description.
		await write(adminA, 'room_set', { room_id: r, title: 'Ops (owner renamed)', description: 'Renamed on the owner' });
		const id = await post(alice, r, 'after the owner renamed the room');
		await inHistory(bob, mr, (m) => m.ext?.remote?.message_id === id);
		const room = await roomRecord(bob, mr);
		if (room?.title !== 'Ops') throw new Error(`mirror room ${JSON.stringify(room)}`);
		return `${(await roomRecord(bob, mirrorThread)).title}; mirror room ${room.title}`;
	});
	await step('a thread made by a mirror user goes to the owner and back', async () => {
		bobThread = (await write(bob, 'room_set', { parent_room_id: mr, title: 'Mirror thread' })).room_id;
		const local = await roomRecord(bob, bobThread);
		if (local?.parent_room_id !== mr) throw new Error(`local thread ${JSON.stringify(local)}`);
		bobThreadOnA = (await threadUnder(alice, r, 'Mirror thread')).room_id;
		await post(bob, bobThread, 'in the mirror thread');
		await inHistory(alice, bobThreadOnA, (m) => m.body?.text === 'in the mirror thread');
		return `${bobThread} ↔ ${bobThreadOnA}`;
	});
	await step('a mirror user creates a thread and posts in it at once: the post lands in the thread on both sides', async () => {
		const thread = (await write(bob, 'room_set', { parent_room_id: mr, title: 'Quick thread' })).room_id;
		const id = await post(bob, thread, 'first in the quick thread');
		const mine = await inHistory(bob, thread, (m) => m.message_id === id, 10_000, 'the post in the mirror thread');
		const onA = await threadUnder(alice, r, 'Quick thread');
		await inHistory(alice, onA.room_id, (m) => m.message_id === mine.ext?.remote?.message_id && m.body?.text === 'first in the quick thread');
		return `${thread} ↔ ${onA.room_id}`;
	});
	await step('a thread title edit from the mirror', async () => {
		const renamed = await write(bob, 'room_set', { room_id: bobThread, title: 'Mirror thread (renamed)' });
		try { await threadUnder(alice, r, 'Mirror thread (renamed)'); } catch (error) {
			const listed = await listRooms(alice, { parent_room_id: r });
			throw new Error(`${error.message}: result ${JSON.stringify(renamed)} for ${bobThread} (${bobThreadOnA} on A); A lists ${JSON.stringify([...(listed.joined ?? []), ...(listed.not_joined ?? [])].map((room) => [room.room_id, room.title]))}`);
		}
		await threadUnder(bob, mr, 'Mirror thread (renamed)');
	});
	await step('a mirror user\'s rename reaches the owner without a message', async () => {
		await cf.rename(bob, 'Bob Renamed');
		// A mirror that sleeps sends it on its next connection: an owner message wakes it.
		await post(alice, p, 'wake for the rename');
		const deadline = Date.now() + 20_000;
		for (;;) {
			const listed = await listRooms(adminA, { room_id: p, members: true });
			const found = (listed.users ?? []).find((u) => u.user_id === `${bobId}@${mirrorB}`);
			if (found?.name === 'Bob Renamed') return;
			if (Date.now() > deadline) throw new Error(JSON.stringify(found));
			await sleep(300);
		}
	});
	await step('after a rename, an owner mention of the mirror user maps to the local user, the text stays', async () => {
		const mention = `${bobId}@${mirrorB}`;
		const id = await post(alice, p, `@${mention} renamed`, { mentions: [mention] });
		const copy = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id);
		if (JSON.stringify(copy.body.mentions) !== JSON.stringify([bobId]) || copy.body.text !== `@${mention} renamed`) throw new Error(JSON.stringify(copy.body));
		const listed = await listRooms(adminB, { room_id: mp, members: true });
		const stray = [...(listed.users ?? []).map((u) => u.user_id), ...(copy.body.mentions ?? [])].filter((id) => id.split('@').length > 2);
		if (stray.length) throw new Error(`stray IDs ${JSON.stringify(stray)}`);
		return copy.body.text;
	});
	await step('a mirror user\'s request id over 128 bytes with its user_id posts', async () => {
		// A client id within 128 bytes whose <user_id>:<id> is longer: the case the recipe covers.
		const id = `long-${'x'.repeat(128 - 5 - Math.max(0, bobId.length - 8))}`;
		if (id.length > 128 || `${bobId}:${id}`.length <= 128) throw new Error(`id ${id.length}, with user ${bobId.length + 1 + id.length}`);
		bob.ws.send(JSON.stringify({ id, method: 'message', params: { room_id: mp, body: { text: 'a long request id' } } }));
		const reply = await bob.waitFor((frame) => frame.id === id, 20_000, 'the long id reply');
		if (!reply.result?.message_id) throw new Error(JSON.stringify(reply));
		const mine = await inHistory(bob, mp, (m) => m.message_id === reply.result.message_id);
		await inHistory(alice, p, (m) => m.message_id === mine.ext?.remote?.message_id);
		return `${id.length} bytes, ${bobId.length + 1 + id.length} with the user_id`;
	});
	await step('a move out of the shared room deletes the copy', async () => {
		const elsewhere = await cf.makeRoom(adminA, { private: false, title: uid('elsewhere') });
		await write(adminA, 'room_join', { room_id: elsewhere, user_id: aliceId });
		const id = await post(alice, p, 'to be moved');
		const copy = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id);
		const moved = await alice.call('message', { room_id: elsewhere, message_id: id, body: { text: 'to be moved' } });
		if (moved.error) return `n/a: the owner refuses the move (${moved.error.code}: ${moved.error.message})`;
		await inHistory(bob, mp, (m) => m.message_id === copy.message_id && m.deleted === true);
		return copy.message_id;
	});
	await step('the owner removes a mirror user\'s remote user: the user\'s next write is refused as removed', async () => {
		const gus = await user(adminB, uid('gus'), [mp]);
		const gusId = gus.you.user_id;
		await post(gus, mp, 'hello from gus');
		await write(adminA, 'room_leave', { room_id: p, user_id: `${gusId}@${mirrorB}` });
		const refused = await gus.call('message', { room_id: mp, body: { text: 'after removal' } });
		// The owner's error: its code, message and data.
		if (refused.error?.code !== -32001 || typeof refused.error.message !== 'string' || !refused.error.message || refused.error.data?.ext?.remote !== 'removed') throw new Error(JSON.stringify(refused));
		// The removal is not copied: Gus stays in the mirror room (after a later owner record has been copied).
		const later = await post(alice, p, 'after gus was removed');
		await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === later);
		const members = await memberIds(adminB, mp);
		// Gus's connection stays open until here: a Go server retires a guest when its last connection closes.
		gus.close();
		if (!members.includes(gusId)) throw new Error(`gus left the mirror room: ${JSON.stringify(members)}`);
		return `${refused.error.code}: ${refused.error.message}`;
	});
	await step('the mirror closes after the linger, and the owner\'s push wakes it', async () => {
		// Seen at the owner's address: B's link connections open and close there.
		const open = () => linkSessions(linkTokens.B).filter((session) => session.closed === undefined);
		if (!linkSessions(linkTokens.B).length) throw new Error('no link connection of B seen');
		// Idle now: no connection open, and none opens for a linger past that (an earlier write's push can dial it again).
		const deadline = Date.now() + 30_000;
		for (;;) {
			while (open().length && Date.now() < deadline) await sleep(250);
			if (open().length) throw new Error(`the mirror never closed (${open().length} open)`);
			const quiet = sessions.length;
			await sleep(LINGER + 1000);
			if (!open().length && sessions.length === quiet) break;
		}
		const before = linkSessions(linkTokens.B).length;
		const id = await post(alice, p, 'wake up');
		await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id, 15_000);
		const after = linkSessions(linkTokens.B);
		if (after.length <= before) throw new Error('the mirror did not connect again');
		// And it sleeps again.
		const again = Date.now() + 20_000;
		while (open().length && Date.now() < again) await sleep(250);
		if (open().length) throw new Error('the mirror did not close again');
		return `connected ${after.length} times`;
	});
	await step('a mirror admin hides a copy, and it stays hidden after the owner\'s edit', async () => {
		const id = await post(alice, p, 'to be hidden');
		const copy = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === id);
		await write(adminB, 'message', { room_id: mp, message_id: copy.message_id, deleted: true });
		await cf.edit(alice, p, id, 'edited after hiding');
		const later = await post(alice, p, 'after the hidden one');
		await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === later);
		// The copy's latest snapshot: an uncompacted page (Cloudflare) holds every snapshot, oldest first.
		const snapshots = ((await bob.call('history', { room_id: mp, limit: 200 })).result?.messages ?? []).filter((m) => m.message_id === copy.message_id);
		const again = snapshots[snapshots.length - 1];
		if (!again?.deleted) throw new Error(JSON.stringify(again));
	});
	let frankId;
	await step('owner down: a mirror user\'s write gets an error, reads still work', async () => {
		alice.close(); adminA.close();
		await A.stop();
		// A join while the owner is down goes once it is back.
		frankId = (await user(adminB, uid('frank'), [mp])).you.user_id;
		const refused = await bob.call('message', { room_id: mp, body: { text: 'while the owner is down' } });
		if (!refused.error) throw new Error(JSON.stringify(refused));
		const page = await bob.call('history', { room_id: mp, limit: 10 });
		if (!page.result?.messages?.length) throw new Error('no history');
		A = await startServer('A');
		adminA = await admin(A);
		alice = await user(adminA, uid('alice'), [p, r]);
		return `${refused.error.code}: ${refused.error.message}`;
	});
	await step('a mirror user\'s join while the owner was down reaches it after its restart', async () => {
		await joinedIn(adminA, p, `${frankId}@${mirrorB}`, true, 60_000);
	});
	await step('the mirror restarts and catches up from its cursor', async () => {
		bob.close(); adminB.close();
		await B.stop();
		const id = await post(alice, p, 'while the mirror was down');
		B = await startServer('B');
		adminB = await admin(B);
		await inHistory(adminB, mp, (m) => m.ext?.remote?.message_id === id, 40_000);
		bob = await user(adminB, uid('bob'), [mp, mr]);
		bobId = bob.you.user_id;
	});
	if (KIND.C) {
		await step('a second mirror C sees B\'s users as remote users of B', async () => {
			C = await startServer('C');
			const adminC = await admin(C);
			const mc = await mirrorConnect(adminC, await invite(adminA, p, C));
			const id = await post(bob, mp, 'from B for C');
			const onC = await inHistory(adminC, mc, (m) => m.body?.text === 'from B for C');
			if (onC.from.user_id !== `${bobId}@${mirrorB}` || onC.from.ext?.remote?.server !== B.url) throw new Error(JSON.stringify(onC));
			mirrorC = { adminC, mc };
			return `${id} → ${onC.from.user_id}`;
		});
		await step('C sees B\'s users\' mentions and reactions', async () => {
			const { adminC, mc } = mirrorC;
			const mention = `${alice.you.user_id}@${ownerA}`;
			await post(bob, mp, `@${mention} from B`, { mentions: [mention] });
			const onC = await inHistory(adminC, mc, (m) => m.body?.text?.endsWith(' from B'));
			if (JSON.stringify(onC.body.mentions) !== JSON.stringify([mention]) || onC.body.text !== `@${mention} from B`) throw new Error(JSON.stringify(onC.body));
			const target = await post(alice, p, 'react to me');
			const onB = await inHistory(bob, mp, (m) => m.ext?.remote?.message_id === target);
			await cf.react(bob, onB.message_id, ['👀']);
			const copyC = await inHistory(adminC, mc, (m) => m.ext?.remote?.message_id === target);
			const deadline = Date.now() + 20_000;
			for (;;) {
				const sets = await reactionsIn(adminC, mc, copyC.message_id);
				if (sets.get(`${bobId}@${mirrorB}`)?.[0] === '👀') return `${onC.body.text}; 👀 from ${bobId}@${mirrorB}`;
				if (Date.now() > deadline) throw new Error(JSON.stringify([...sets]));
				await sleep(300);
			}
		});
		await step('a mirror user deletes their message: deleted on the owner and both mirrors', async () => {
			const { adminC, mc } = mirrorC;
			const id = await post(bob, mp, 'to delete from B');
			const mine = await inHistory(bob, mp, (m) => m.message_id === id);
			const ownerId = mine.ext?.remote?.message_id;
			const onC = await inHistory(adminC, mc, (m) => m.ext?.remote?.message_id === ownerId);
			await cf.remove(bob, mp, id);
			await inHistory(alice, p, (m) => m.message_id === ownerId && m.deleted === true);
			await inHistory(bob, mp, (m) => m.message_id === id && m.deleted === true);
			await inHistory(adminC, mc, (m) => m.message_id === onC.message_id && m.deleted === true);
		});
	}
	// ---- embeds (recipe Mapping, "Embeds, uploads, …"): carried as embeds, never as text ----
	const mirrors = () => [{ side: 'B', client: bob, room: mp }, ...(mirrorC ? [{ side: 'C', client: mirrorC.adminC, room: mirrorC.mc }] : [])];
	/** No snapshot of a copy a mirror's client saw carried an incomplete embed (a pending upload, or live text). */
	const neverIncomplete = async (mirror, ownerId) => {
		const seen = await seenSnapshots(mirror.client, mirror.room, (m) => m.ext?.remote?.message_id === ownerId);
		const logIds = [...new Set(seen.map((m) => m.log_id))];
		const early = new Map();
		for (const m of seen) {
			const incomplete = (m.body?.embeds ?? []).filter((embed) => !complete(embed));
			if (incomplete.length) early.set(m.log_id, { log_id: m.log_id, text: m.body?.text, embeds: m.body.embeds });
		}
		if (early.size) throw new Error(`${mirror.side} carried an incomplete embed in ${early.size} of its ${logIds.length} snapshots (copy ${seen[0]?.message_id}): ${JSON.stringify([...early.values()])}`);
		return logIds.length;
	};
	/** Runs `check` for each mirror, all of them even after one fails: its notes, or every mirror's problem. */
	const eachMirror = async (check) => {
		const notes = [], problems = [];
		for (const mirror of mirrors()) {
			try { notes.push(await check(mirror)); } catch (error) { problems.push(error.message.startsWith(`${mirror.side}`) ? error.message : `${mirror.side}: ${error.message}`); }
		}
		if (problems.length) throw new Error(problems.join(' | '));
		return notes.join('; ');
	};
	let embedCase;
	await step('embeds: an owner\'s upload and iframe reach each mirror as embeds, with the owner\'s url and og, the copy\'s own embed_ids, and A\'s text', async () => {
		const uploads = (await capabilities(A.url)).includes('embed:upload');
		const notes = [];
		const text = 'embeds from the owner';
		// The first is kept by the save below; the iframe is removed by it.
		const first = uploads ? { kind: 'upload', title: 'dots.png' } : { kind: 'html', title: 'First', html: '<p>first</p>' };
		if (!uploads) notes.push(`upload n/a: A (${A.kind}) does not offer embed:upload, an html embed instead`);
		const sent = [first, { kind: 'iframe', title: 'A frame', url: 'https://example.com/frame', height: 120 }];
		const result = await write(alice, 'message', { room_id: p, body: { text, embeds: sent } });
		const id = result.message_id;
		if (uploads) {
			const pending = (result.embeds ?? []).find((embed) => embed.kind === 'upload');
			if (!pending?.write_url) throw new Error(`no write_url for the upload: ${JSON.stringify(result)}`);
			// The mirrors have the pending snapshot a while before the file is written.
			await sleep(1500);
			const answer = await httpPut(pending.write_url, [png(4, 3)], { contentType: 'image/png' });
			if (answer.status >= 300) throw new Error(`PUT ${pending.write_url}: ${answer.status} ${answer.text}`);
		}
		const owner = await latest(alice, p, (m) => m.message_id === id, (m) => !uploads || (m.body?.embeds ?? []).some((embed) => embed.kind === 'upload' && embed.url), 20_000, 'owner snapshot with the upload written');
		if ((owner.body.embeds ?? []).length !== sent.length) throw new Error(`owner ${JSON.stringify(owner.body)}`);
		const ownerFirst = owner.body.embeds[0];
		if (uploads && !ownerFirst.og) notes.push('the owner set no og on the upload');
		const copies = {};
		embedCase = { id, owner, copies, uploads };
		const checked = await eachMirror(async (mirror) => {
			const copy = await latest(mirror.client, mirror.room, (m) => m.ext?.remote?.message_id === id, (m) => (m.body?.embeds ?? []).length === owner.body.embeds.length, 30_000, `${mirror.side}'s copy with ${owner.body.embeds.length} embeds`);
			const ids = checkCopy(mirror.side, copy, owner);
			copies[mirror.side] = copy;
			return `${mirror.side} ${copy.message_id}: ids ${ids.join(',')} (owner ${owner.body.embeds.map((embed) => embed.embed_id).join(',')})`;
		});
		return `${uploads ? `upload url ${ownerFirst.url}, og ${JSON.stringify(ownerFirst.og)}; ` : ''}${[...notes, checked].join('; ')}`;
	});
	await step('embeds: a pending upload waits: no copy carries the owner\'s upload before it has its url', async () => {
		if (!embedCase) throw new Error('no message from the step before');
		if (!embedCase.uploads) return `n/a: A (${A.kind}) does not offer embed:upload`;
		return eachMirror(async (mirror) => `${mirror.side}: ${await neverIncomplete(mirror, embedCase.id)} snapshots seen, none incomplete`);
	});
	await step('embeds: an owner\'s save keeps the first embed, removes the iframe and adds html: each copy keeps its embed_id for the kept one, drops the removed one, adds the new one', async () => {
		if (!embedCase) throw new Error('no message from the step before');
		const { id, owner, copies } = embedCase;
		const kept = owner.body.embeds[0];
		const text = 'embeds from the owner (saved)';
		const keep = { embed_id: kept.embed_id, kind: kept.kind, ...(kept.title !== undefined ? { title: kept.title } : {}), ...(kept.html !== undefined ? { html: kept.html } : {}) };
		await write(alice, 'message', { room_id: p, message_id: id, body: { text, embeds: [keep, { kind: 'html', title: 'Added', html: '<b>added</b>' }] } });
		const saved = await latest(alice, p, (m) => m.message_id === id, (m) => m.body?.text === text, 20_000, 'owner snapshot of the save');
		const [first, added, ...rest] = saved.body.embeds ?? [];
		// The owner's part (§4.8.2): the kept embed keeps its embed_id and what the server owns.
		if (rest.length || first?.embed_id !== kept.embed_id || added?.kind !== 'html' || !sameJSON(without(first, 'title'), without(kept, 'title'))) throw new Error(`owner save ${JSON.stringify(saved.body.embeds)} from ${JSON.stringify(owner.body.embeds)}`);
		return eachMirror(async (mirror) => {
			const before = copies[mirror.side];
			if (!before) throw new Error('no copy from the step before');
			const copy = await latest(mirror.client, mirror.room, (m) => m.ext?.remote?.message_id === id, (m) => m.body?.text === text, 30_000, `${mirror.side}'s copy of the save`);
			const ids = checkCopy(mirror.side, copy, saved);
			const old = before.body.embeds.map((embed) => embed.embed_id);
			if (copy.message_id !== before.message_id) throw new Error(`${mirror.side}: the save made another copy ${copy.message_id} (was ${before.message_id})`);
			if (ids[0] !== old[0]) throw new Error(`${mirror.side}: the kept embed's embed_id ${ids[0]} was ${old[0]}`);
			if (copy.body.embeds.some((embed) => embed.kind === 'iframe')) throw new Error(`${mirror.side}: the removed iframe is still there`);
			if (old.includes(ids[1])) throw new Error(`${mirror.side}: the added embed took an earlier embed_id ${ids[1]} (${JSON.stringify(old)})`);
			return `${mirror.side}: kept ${ids[0]}, removed ${old[1]}, added ${ids[1]}`;
		});
	});
	await step('embeds: an owner\'s terminal reaches each copy only once it ends, with its output', async () => {
		if (!(await capabilities(A.url)).includes('embed:terminal')) return `n/a: A (${A.kind}) does not offer embed:terminal`;
		const text = 'a terminal from the owner';
		const result = await write(alice, 'message', { room_id: p, body: { text, embeds: [{ kind: 'terminal', title: 'make test' }] } });
		const id = result.message_id;
		const writeUrl = (result.embeds ?? []).find((embed) => embed.kind === 'terminal')?.write_url;
		if (!writeUrl) throw new Error(`no write_url for the terminal: ${JSON.stringify(result)}`);
		const during = [];
		const answer = await httpPut(writeUrl, [Buffer.from('running\r\n'), Buffer.from('\u001b[32mok\u001b[0m  2 tests\r\n')], {
			between: async () => {
				// While it is live: the owner's snapshot has its url, a copy has no terminal.
				const live = await latest(alice, p, (m) => m.message_id === id, (m) => (m.body?.embeds ?? []).some((embed) => embed.kind === 'terminal' && embed.url), 10_000, 'live terminal').then(() => 'live', () => 'not live yet');
				await sleep(2000);
				for (const mirror of mirrors()) {
					const seen = await seenSnapshots(mirror.client, mirror.room, (m) => m.ext?.remote?.message_id === id);
					during.push(`${mirror.side}: ${seen.length ? `copy with ${seen[seen.length - 1].body?.embeds?.length ?? 0} embeds` : 'no copy yet'} (owner ${live})`);
				}
			},
		});
		if (answer.status >= 300) throw new Error(`PUT ${writeUrl}: ${answer.status} ${answer.text}`);
		const owner = await latest(alice, p, (m) => m.message_id === id, (m) => (m.body?.embeds ?? []).some((embed) => embed.kind === 'terminal' && typeof embed.output === 'string'), 20_000, 'owner snapshot with the output');
		const checked = await eachMirror(async (mirror) => {
			const copy = await latest(mirror.client, mirror.room, (m) => m.ext?.remote?.message_id === id, (m) => (m.body?.embeds ?? []).length === owner.body.embeds.length, 30_000, `${mirror.side}'s copy with the terminal`);
			checkCopy(mirror.side, copy, owner);
			return `${mirror.side}: ${await neverIncomplete(mirror, id)} snapshots seen, none incomplete`;
		});
		return `${checked}; output ${JSON.stringify(owner.body.embeds.find((embed) => embed.kind === 'terminal').output)}; while live: ${during.join(', ')}`;
	});
	await step('a link acts only in its rooms, and makes or saves only threads as its remote users', async () => {
		const link = await cf.signIn(A.url, new URLSearchParams((await invite(adminA, r, { url: 'ws://127.0.0.1:10/ws' })).split('#')[1]).get('token'));
		const q = await cf.makeRoom(adminA, { private: false, title: uid('Unshared') });
		const as = (method, params, userId = 'zoe') => link.call(method, { ...params, ...(userId !== null ? { ext: { remote: { user_id: userId } } } : {}) });
		const expectError = (what, reply, code, notJoined) => {
			if (reply.error?.code !== code || (notJoined && reply.error.data?.ext?.remote !== 'not_joined')) throw new Error(`${what}: ${JSON.stringify(reply)}`);
		};
		try {
			// room_leave, as every act-as request, only in the link's rooms.
			expectError('room_leave of a public room the link is not in', await as('room_leave', { room_id: q }), -32001, true);
			// A room the link cannot see is invalid_params, as an unknown room is, without data: its ID tells nothing.
			expectError('room_leave of a private room the link cannot see', await as('room_leave', { room_id: p }), -32602, false);
			expectError('message in a public room the link is not in', await as('message', { room_id: q, body: { text: 'x' } }), -32001, true);
			// room_set: a thread of a joined room, as a remote user, and nothing else.
			expectError('the link\'s own room_set', await as('room_set', { parent_room_id: r, title: 'Own' }, null), -32001, false);
			expectError('a save of the room itself', await as('room_set', { room_id: r, title: 'Taken over' }), -32001, false);
			const made = await as('room_set', { parent_room_id: r, title: 'Zoe private thread', private: true });
			if (made.error) return `a private thread refused: ${made.error.code}: ${made.error.message}`;
			// Made: every member of the room sees it.
			const seen = await threadUnder(alice, r, 'Zoe private thread');
			if (seen.room_id !== made.result.room_id) throw new Error(JSON.stringify(seen));
			return `thread ${made.result.room_id}${seen.private ? ' (private, but listed to every member)' : ''}`;
		} finally {
			link.close();
			await write(adminA, 'room_leave', { room_id: r, user_id: link.you.user_id });
		}
	});
	await step('a link\'s webhook is on its own server alone, and is a records webhook', async () => {
		// Protocol v11: a link's wake-up is a push_register of kind webhook, trigger records, mode thin,
		// whose url is on the host and port of the link's server (http on a loopback host).
		const elsewhere = 'ws://127.0.0.1:9/ws';
		const link = await cf.signIn(A.url, new URLSearchParams((await invite(adminA, r, { url: elsewhere })).split('#')[1]).get('token'));
		const params = { kind: 'webhook', triggers: ['records'], mode: 'thin' };
		const offered = link.frames.find((f) => f.method === 'server')?.params?.push?.webhook;
		const refused = await link.call('push_register', { ...params, url: 'http://127.0.0.1:10/remote/wake/x' });
		const taken = await link.call('push_register', { ...params, url: 'http://127.0.0.1:9/remote/wake/x' });
		link.close();
		await write(adminA, 'room_leave', { room_id: r, user_id: link.you.user_id });
		if (offered && !(offered.triggers?.includes('records') && (offered.modes ?? ['full']).includes('thin'))) throw new Error(`server.push.webhook ${JSON.stringify(offered)}`);
		if (!refused.error || !taken.result) throw new Error(`elsewhere ${JSON.stringify(refused)}, on its server ${JSON.stringify(taken)}`);
		return `elsewhere ${refused.error.code}: ${refused.error.message}; on its server: ${taken.result.state}`;
	});
	await step('the owner removes the link from one thread: that mirror thread stops, the mirror room goes on', async () => {
		const listed = await listRooms(adminA, { room_id: ownerThread, members: true });
		const link = (listed.users ?? []).find((u) => sameAddress(u.ext?.remote?.server, B.url) && !u.ext.remote.user_id);
		if (!link) throw new Error(`no link of B in ${JSON.stringify(listed.users)}`);
		await write(adminA, 'room_leave', { room_id: ownerThread, user_id: link.user_id });
		const deadline = Date.now() + 20_000;
		let refused;
		for (;;) {
			refused = await bob.call('message', { room_id: mirrorThread, body: { text: 'after the link left the thread' } });
			if (refused.error) break;
			if (Date.now() > deadline) throw new Error('the mirror thread still takes writes');
			await sleep(1000);
		}
		const id = await post(bob, mr, 'the mirror room goes on');
		const mine = await inHistory(bob, mr, (m) => m.message_id === id);
		await inHistory(alice, r, (m) => m.message_id === mine.ext?.remote?.message_id);
		return `${refused.error.code}: ${refused.error.message}`;
	});
	await step('the owner removes the link from a room: its mirror room stops', async () => {
		const listed = await listRooms(adminA, { room_id: r, members: true });
		const link = (listed.users ?? []).find((u) => u.ext?.remote?.server === B.url && !u.ext.remote.user_id);
		if (!link) throw new Error(`no link of B in ${JSON.stringify(listed.users)}`);
		await write(adminA, 'room_leave', { room_id: r, user_id: link.user_id });
		const deadline = Date.now() + 20_000;
		for (;;) {
			const refused = await bob.call('message', { room_id: mr, body: { text: 'after the link left' } });
			if (refused.error) return `${refused.error.code}: ${refused.error.message}`;
			if (Date.now() > deadline) throw new Error('the mirror room still takes writes');
			await sleep(1000);
		}
	});
	await step('after the owner removed the link, its remote users write again once the room is shared again', async () => {
		const mr2 = await mirrorConnect(adminB, await invite(adminA, r, B));
		await write(adminB, 'room_join', { room_id: mr2, user_id: bobId });
		const id = await post(bob, mr2, 'back after the link was removed');
		const mine = await inHistory(bob, mr2, (m) => m.message_id === id);
		await inHistory(alice, r, (m) => m.message_id === mine.ext?.remote?.message_id);
		return `${mr2}`;
	});
	await step('/remote unshare from the mirror stops it', async () => {
		await cf.command(adminB, mp, '/remote unshare');
		const refused = await bob.call('message', { room_id: mp, body: { text: 'after unshare' } });
		if (!refused.error) throw new Error(JSON.stringify(refused));
		const id = await post(alice, p, 'after unshare on the owner');
		await sleep(3000);
		const page = await adminB.call('history', { room_id: mp, limit: 200 });
		if ((page.result?.messages ?? []).some((m) => m.ext?.remote?.message_id === id)) throw new Error('copied after unshare');
	});
	await step('feature off: no ext:remote capability', async () => {
		bob.close(); adminB.close();
		await B.stop();
		B = await startServer('B', { federation: false });
		const c = await cf.connect(B.url);
		const server = c.frames.find((f) => f.method === 'server') ?? (await c.waitFor((f) => f.method === 'server', 5000).catch(() => undefined));
		c.close();
		// cf.connect consumes the server frame: read the capabilities from a fresh raw connection.
		const ws = new WebSocket(B.url);
		const frame = await new Promise((resolve, reject) => { ws.onmessage = ({ data }) => resolve(JSON.parse(data)); ws.onerror = reject; });
		ws.close();
		if (frame.params.capabilities.includes('ext:remote')) throw new Error(JSON.stringify(frame.params.capabilities));
		void server;
		return frame.params.capabilities.join(',');
	});
} finally {
	await A?.stop();
	await B?.stop();
	await C?.stop();
	const failed = results.filter((result) => !result.ok);
	console.log(`\n${results.length - failed.length}/${results.length} passed`);
	relayA?.closeAllConnections?.();
	relayA?.close();
	process.exit(failed.length ? 1 : 0);
}
