// cloudflare-export.ts writes the ARCHIVE.md v1 file that
// apron-server-cloudflare's exportArchive (@apron/archive) writes of an
// archive's history: every room, the users they name, and each room's
// records, as its backups do. aprond's TestArchiveFromCloudflare imports
// the files it wrote, cloudflare-<scene>.jsonl here.
//
// To write them again, from a checkout of apron-server-cloudflare:
//
//	for scene in rich team; do
//	  node --experimental-strip-types aprond/testdata/archive/cloudflare-export.ts \
//	    ../apron-server-cloudflare packages/archive/test/fixtures/scenes/$scene.jsonl \
//	    > aprond/testdata/archive/cloudflare-$scene.jsonl
//	done
import { readFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { pathToFileURL } from "node:url";

const [checkout, scene] = process.argv.slice(2);
if (!checkout || !scene) throw new Error("usage: cloudflare-export.ts <apron-server-cloudflare checkout> <scene.jsonl, relative to it>");
const archive = (file: string) => import(pathToFileURL(resolve(checkout, "packages/archive/src", file)).href);
const { readArchive, jsonlWriter } = await archive("format.ts");
const { exportArchive } = await archive("export.ts");

const collected = readArchive(readFileSync(join(checkout, scene), "utf8"));
// The archive as a server's storage serves it (ArchiveSource): each room's
// records a page at a time, a move in both rooms' histories.
const source = {
	rooms: async () => collected.rooms.map((room: { listing: unknown }) => ({ listing: room.listing, joined: false })),
	users: async (ids: string[]) => collected.users.filter((user: { user_id: string }) => ids.includes(user.user_id)),
	async *records(roomId: string) {
		const own = collected.records.filter((record: { room_id: string; record_json: string }) =>
			record.room_id === roomId || JSON.parse(record.record_json).prev_room_id === roomId);
		for (let start = 0; start < own.length; start += 100) yield own.slice(start, start + 100);
	},
};
await exportArchive(source, jsonlWriter(async (line: string) => {
	process.stdout.write(line);
}), { header: { server: collected.header.server }, exportedAt: "2026-12-30T00:00:00.000Z" });
