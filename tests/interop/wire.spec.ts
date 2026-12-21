import { execFileSync, spawn, type ChildProcess } from 'node:child_process';
import { once } from 'node:events';
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync } from 'node:fs';
import path from 'node:path';
import { createInterface } from 'node:readline';
import { fileURLToPath } from 'node:url';
import { expect, test } from '@playwright/test';
import { ChatClient, DEFAULT_ROOM_ID, userIn, type RoomSnapshot } from '../../.apron-web/src/lib/protocol/client';
import type { Identity } from '../../.apron-web/src/lib/protocol/types';

type ObjectValue = Record<string, unknown>;
type Step =
	| { receive: ObjectValue }
	| { request: { as: string; match: ObjectValue } }
	| { reply: { to: string; result?: ObjectValue; error?: ObjectValue } }
	| { send: { as: string; room?: string; text: string; format: 'plain' | 'markdown'; reply_to?: string; mentions?: string[] } }
	| { command: { as: string; room?: string; text: string; mentions?: string[] } }
	| { editMessage: { as: string; message_id: string; text: string } }
	| { moveMessage: { as: string; message_id: string; room: string } }
	| { deleteMessage: { as: string; message_id: string } }
	| { react: { as: string; message_id: string; emojis: string[] } }
	| { mute: { as: string; mute: number | boolean } }
	| { createRoom: { as: string; parent_room_id?: string; title?: string; description?: string } }
	| { updateRoom: { as: string; room: string; title?: string | null; description?: string | null } }
	| { joinRoom: { as: string; room: string } }
	| { leaveRoom: { as: string; room: string } }
	| { listRooms: { as: string; parent_room_id?: string } }
	| { loadRoom: { as: string; room: string } }
	| { loadOlder: { as: string; room: string } }
	| { idle: number | false }
	| { disconnect: true }
	| { expect: ObjectValue };
interface Fixture {
	format: number;
	kind: string;
	name: string;
	variants: { name: string; steps: Step[] }[];
	expected: ObjectValue;
}

const MUTATIONS = new Set(['message', 'command', 'room_set', 'room_join', 'room_leave', 'reactions', 'status']);
const OPERATIONS = ['send', 'command', 'editMessage', 'moveMessage', 'deleteMessage', 'react', 'mute', 'createRoom', 'updateRoom', 'joinRoom', 'leaveRoom', 'listRooms', 'loadRoom', 'loadOlder'];

const directory = path.dirname(fileURLToPath(import.meta.url));
const repository = path.resolve(directory, '../..');
const fixtureDirectory = path.join(repository, 'testdata/apron/tests/fixtures/wire/session');
const fixtures: Fixture[] = readdirSync(fixtureDirectory).filter((file) => file.endsWith('.json')).sort()
	.map((file) => JSON.parse(readFileSync(path.join(fixtureDirectory, file), 'utf8')));

let peer: ChildProcess;
let peerUrl: string;
let scratch: string;

test.beforeAll(async () => {
	test.setTimeout(60_000);
	mkdirSync(path.join(directory, 'test-results'), { recursive: true });
	scratch = mkdtempSync(path.join(directory, 'test-results/wire-peer-'));
	const executable = path.join(scratch, 'peer');
	execFileSync('go', ['build', '-o', executable, path.join(directory, 'wire-peer.go')], {
		cwd: repository, timeout: 30_000
	});
	peer = spawn(executable, [], { stdio: ['ignore', 'pipe', 'inherit'] });
	const lines = createInterface({ input: peer.stdout! });
	try {
		const [line] = await once(lines, 'line', { signal: AbortSignal.timeout(5_000) });
		peerUrl = line;
	} finally {
		lines.close();
	}
});

test.afterAll(async () => {
	try {
		if (peer && peer.exitCode === null) {
			const exited = once(peer, 'exit', { signal: AbortSignal.timeout(5_000) });
			peer.kill('SIGTERM');
			await exited;
		}
	} finally {
		if (peer?.exitCode === null) peer.kill('SIGKILL');
		if (scratch) rmSync(scratch, { recursive: true, force: true });
	}
});

async function control(route: string, body?: ObjectValue): Promise<Response> {
	const response = await fetch(`${peerUrl}${route}`, {
		method: route === '/next' ? 'GET' : 'POST',
		...(body ? { body: JSON.stringify(body) } : {}),
		signal: AbortSignal.timeout(5_000)
	});
	expect(response.ok, `${route}: ${response.status}`).toBe(true);
	return response;
}

const byString = (left: string, right: string) => left < right ? -1 : left > right ? 1 : 0;

/** The room projection of testdata/apron/tests/fixtures/wire/README.md, from the client's public snapshot. */
function projectRoom(client: ChatClient, room: RoomSnapshot): ObjectValue {
	const record = room.record;
	const has = (key: string) => record !== undefined && Object.hasOwn(record, key);
	return {
		room_id: room.id,
		...(has('log_id') ? { log_id: record!.log_id } : {}),
		...(has('parent_room_id') ? { parent_room_id: record!.parent_room_id } : {}),
		...(has('title') ? { title: record!.title } : {}),
		...(has('description') ? { description: record!.description } : {}),
		...(has('ext') ? { ext: record!.ext } : {}),
		messages: room.timeline.order.map((id) => {
			const reactions = room.timeline.reactions[id];
			return {
				// The record as logged (README "Room projection"), not as a timeline shows its sender (`ChatClient.recorded`).
				...client.recorded(room.timeline.events[id]),
				...(reactions ? { reactions: reactions.map(({ emoji, user_ids }) => ({ emoji, user_ids })) } : {})
			};
		})
	};
}

/**
 * A message's sender as the fixtures project it (README "Session state"):
 * the rendered user, less any field its kept object holds as cleared (an
 * empty value, "", [], {}), which is omitted rather than taken from `from`.
 */
function senderOf(snapshot: ReturnType<ChatClient['snapshot']>, from: Identity): Identity {
	const rendered = userIn(snapshot, from);
	let id = from.user_id;
	for (let hops = 0; hops < 8 && snapshot.userAliases[id] !== undefined; hops += 1) id = snapshot.userAliases[id];
	const kept = snapshot.users[id] ?? snapshot.users[from.user_id];
	if (!kept) return rendered;
	const cleared = (value: unknown) => value === '' || (Array.isArray(value) && value.length === 0) ||
		(isObject(value) && Object.keys(value).length === 0);
	return Object.fromEntries(Object.entries(rendered)
		.filter(([key]) => key === 'user_id' || !(Object.hasOwn(kept, key) && cleared(kept[key])))) as Identity;
}

/** A kept user object less `seen`, which the session state keeps under its own key (README "Session state"). */
function withoutSeen(user: Identity): Identity {
	const { seen: _seen, ...rest } = user as Identity & { seen?: unknown };
	return rest as Identity;
}

function keptUser(snapshot: ReturnType<ChatClient['snapshot']>, id: string): Identity {
	const user = withoutSeen(snapshot.users[id]);
	if (!snapshot.heldStatuses?.includes(id)) return user;
	const { status: _held, ...kept } = user;
	return kept;
}

/** The kept `seen` of each kept user whose kept `status` is `offline` (README "Session state"). */
function keptSeen(snapshot: ReturnType<ChatClient['snapshot']>): Record<string, string> {
	return Object.fromEntries(Object.keys(snapshot.users).sort(byString).flatMap((id) => {
		const seen = (snapshot.users[id] as Identity & { seen?: unknown }).seen;
		return keptUser(snapshot, id).status === 'offline' && typeof seen === 'string' ? [[id, seen]] : [];
	}));
}

function logicalState(client: ChatClient, operations: Record<string, string>): ObjectValue {
	const snapshot = client.snapshot();
	// The default room before its `room_id` is known is the client's own placeholder, not a room;
	// a room open without joining it is not visible either.
	const rooms = snapshot.rooms.filter((room) => room.id !== DEFAULT_ROOM_ID && room.joined);
	return JSON.parse(JSON.stringify({
		you: snapshot.you ?? null,
		capabilities: [...(snapshot.server?.capabilities ?? [])].sort(byString),
		rooms: [...rooms].sort((left, right) => byString(left.id, right.id)).map((room) => projectRoom(client, room)),
		typing: snapshot.typing
			.map((entry) => ({ room_id: entry.room, from: entry.from }))
			.sort((left, right) => byString(left.room_id, right.room_id) || byString(left.from.user_id, right.from.user_id)),
		// The kept users: a status only held on screen through a resume is not kept (README "Session state").
		users: Object.fromEntries(Object.keys(snapshot.users).sort(byString).map((id) => [id, keptUser(snapshot, id)])),
		seen: keptSeen(snapshot),
		members: Object.fromEntries(rooms.filter((room) => room.members !== undefined).sort((left, right) => byString(left.id, right.id))
			.map((room) => [room.id, room.members!.map((member) => member.user_id).sort(byString)])),
		senders: Object.fromEntries(rooms.flatMap((room) => room.timeline.order.map((id) => [id, senderOf(snapshot, room.timeline.events[id].from)]))),
		notices: snapshot.rooms.flatMap((room) => room.notices)
			.sort((left, right) => left.at - right.at || byString(left.key, right.key))
			.map(({ room_id, from, body }) => ({ room_id, from, ...(body ? { body } : {}) })),
		directory: (snapshot.directory ?? []).map((listing) => listing.id),
		// The mutes in effect, `""` for the one without `room_id`: `true` until unmuted, else "timed".
		mutes: Object.fromEntries([
			...(snapshot.mutedUntil !== undefined ? [['', snapshot.mutedUntil] as const] : []),
			...Object.entries(snapshot.roomMutes ?? {})
		].sort(([left], [right]) => byString(left, right)).map(([room, until]) => [room, until === true ? true : 'timed'])),
		operations
	}));
}

/** Only the given keys of the expected state (README "Session state"). */
function pick(state: ObjectValue, expected: ObjectValue): ObjectValue {
	return Object.fromEntries(Object.keys(expected).map((key) => [key, state[key]]));
}

/**
 * The recursive subset of `actual` described by `expected`: objects keep the
 * listed keys, arrays and scalars compare exactly.
 */
function restrict(actual: unknown, expected: unknown): unknown {
	if (!isObject(expected) || !isObject(actual)) return actual;
	const result: ObjectValue = {};
	for (const key of Object.keys(expected)) {
		if (Object.hasOwn(actual, key)) Object.defineProperty(result, key, { value: restrict(actual[key], expected[key]), enumerable: true, writable: true, configurable: true });
	}
	return result;
}

function isObject(value: unknown): value is ObjectValue {
	return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function paramsOf(frame: ObjectValue): ObjectValue | undefined {
	return isObject(frame.params) ? frame.params : undefined;
}

for (const fixture of fixtures) {
	for (const variant of fixture.variants) {
		for (const envelope of ['minimal', 'jsonrpc'] as const) {
			test(`${fixture.name} / ${variant.name} / ${envelope}`, async () => {
				expect(fixture.format).toBe(4);
				expect(fixture.kind).toBe('session');
				// The fixtures page a room with no checkpoint forward from its lower bound, and interleave history
				// requests, several out at once, which the protocol allows; the client's defaults are its newest
				// page and one history request at a time, so it's asked for the fixtures' way, as its own test does.
				const client = new ChatClient(peerUrl.replace('http:', 'ws:') + '/ws', '', undefined, undefined, { historyStart: 'forward', historyConcurrency: Infinity });
				const requests = new Map<string, ObjectValue>();
				const unmatched: ObjectValue[] = [];
				const operations: Record<string, string> = {};
				/** When the latest `idle` step with seconds ran, which a `status` reporting them may add to. */
				let idleAt = 0;
				const wire = (frame: ObjectValue) => envelope === 'jsonrpc' ? { ...frame, jsonrpc: '2.0' } : frame;
				const track = (as: string, promise: Promise<unknown>) => {
					expect(Object.hasOwn(operations, as), `duplicate operation ${as}`).toBe(false);
					operations[as] = 'pending';
					promise.then(() => { operations[as] = 'fulfilled'; }, () => { operations[as] = 'rejected'; });
				};
				client.start();
				let connection: string;
				try {
					connection = await (await control('/next')).json();
					for (const [index, step] of variant.steps.entries()) {
						const kind = Object.keys(step)[0];
						await test.step(`step ${index + 1}: ${kind}`, async () => {
							expect(Object.keys(step)).toHaveLength(1);
							if ('receive' in step) {
								await control(`/connections/${connection}/send`, wire(structuredClone(step.receive)));
							} else if ('request' in step) {
								const { as } = step.request;
								let { match } = step.request;
								expect(requests.has(as), `duplicate capture ${as}`).toBe(false);
								const wanted = isObject(match.params) ? match.params : {};
								// A `status` also matches by which of `idle` and `mute` it carries, so the two queue separately.
								const carries = (frame: ObjectValue, key: string) => Object.hasOwn(paramsOf(frame) ?? {}, key) === Object.hasOwn(wanted, key);
								const selects = (frame: ObjectValue) => frame.method === match.method &&
									paramsOf(frame)?.room_id === wanted.room_id &&
									paramsOf(frame)?.message_id === wanted.message_id &&
									(match.method !== 'status' || (carries(frame, 'idle') && carries(frame, 'mute')));
								let position = unmatched.findIndex(selects);
								while (position < 0) {
									unmatched.push(await (await control(`/connections/${connection}/receive`)).json());
									position = unmatched.findIndex(selects);
								}
								const [frame] = unmatched.splice(position, 1);
								const idle = paramsOf(frame)?.idle;
								if (typeof wanted.idle === 'number') {
									// Time passes before the client sends: up to the whole seconds since the `idle` step.
									expect(idle).toBeGreaterThanOrEqual(wanted.idle);
									expect(idle).toBeLessThanOrEqual(wanted.idle + Math.floor((Date.now() - idleAt) / 1000));
									match = { ...match, params: { ...wanted, idle } };
								}
								expect(restrict(frame, match)).toEqual(match);
								if (MUTATIONS.has(match.method as string)) expect(frame.params).toEqual(match.params);
								if ('jsonrpc' in frame) expect(frame.jsonrpc).toBe('2.0');
								expect(typeof frame.id).toBe('string');
								expect([...requests.values()].some((previous) => previous.id === frame.id), 'new operation reuses a request ID').toBe(false);
								requests.set(as, frame);
							} else if ('reply' in step) {
								const request = requests.get(step.reply.to);
								expect(request, `uncaptured request ${step.reply.to}`).toBeDefined();
								const { to: _, ...result } = step.reply;
								await control(`/connections/${connection}/send`, wire({ id: request!.id, ...result }));
							} else if ('send' in step) {
								const { as, room, text, format, reply_to, mentions } = step.send;
								track(as, client.send(room ?? DEFAULT_ROOM_ID, text, format, {
									...(reply_to !== undefined ? { replyTo: reply_to } : {}),
									...(mentions !== undefined ? { mentions } : {})
								}).promise);
							} else if ('command' in step) {
								const { as, room, text, mentions } = step.command;
								track(as, client.command(room ?? DEFAULT_ROOM_ID, text, mentions !== undefined ? { mentions } : {}).promise);
							} else if ('editMessage' in step) {
								const { as, message_id, text } = step.editMessage;
								track(as, client.editMessage(message_id, text).promise);
							} else if ('moveMessage' in step) {
								const { as, message_id, room } = step.moveMessage;
								track(as, client.moveMessage(message_id, room).promise);
							} else if ('deleteMessage' in step) {
								const { as, message_id } = step.deleteMessage;
								track(as, client.deleteMessage(message_id).promise);
							} else if ('react' in step) {
								const { as, message_id, emojis } = step.react;
								track(as, client.react(message_id, emojis).promise);
							} else if ('mute' in step) {
								const { as, mute } = step.mute;
								track(as, client.setMute(mute));
							} else if ('idle' in step) {
								// Not an operation: what the page would say once its wait for input is over.
								if (step.idle === false) client.setIdle(false);
								else {
									idleAt = Date.now();
									client.setIdle(true, idleAt - step.idle * 1000);
								}
							} else if ('createRoom' in step) {
								const { as, parent_room_id, title, description } = step.createRoom;
								track(as, client.createRoom({
									...(parent_room_id !== undefined ? { parentRoomId: parent_room_id } : {}),
									...(title !== undefined ? { title } : {}),
									...(description !== undefined ? { description } : {})
								}).promise);
							} else if ('updateRoom' in step) {
								const { as, room, ...patch } = step.updateRoom;
								track(as, client.updateRoom(room, {
									...(Object.hasOwn(patch, 'title') ? { title: patch.title } : {}),
									...(Object.hasOwn(patch, 'description') ? { description: patch.description } : {})
								}).promise);
							} else if ('joinRoom' in step) {
								track(step.joinRoom.as, client.joinRoom(step.joinRoom.room).promise);
							} else if ('leaveRoom' in step) {
								track(step.leaveRoom.as, client.leaveRoom(step.leaveRoom.room).promise);
							} else if ('listRooms' in step) {
								track(step.listRooms.as, client.listRooms(step.listRooms.parent_room_id));
							} else if ('loadRoom' in step) {
								const { as, room } = step.loadRoom;
								track(as, client.loadRoom(room));
							} else if ('loadOlder' in step) {
								const { as, room } = step.loadOlder;
								track(as, client.loadOlder(room));
							} else if ('disconnect' in step) {
								await control(`/connections/${connection}/close`);
								unmatched.length = 0;
								connection = await (await control('/next')).json();
							} else if ('expect' in step) {
								await expect.poll(() => pick(logicalState(client, operations), step.expect)).toEqual(step.expect);
							} else {
								throw new Error(`Unknown fixture step: ${JSON.stringify(step)} (operations: ${OPERATIONS.join(', ')})`);
							}
						});
					}
					await expect.poll(() => pick(logicalState(client, operations), fixture.expected)).toEqual(fixture.expected);
				} finally {
					client.stop();
				}
			});
		}
	}
}
