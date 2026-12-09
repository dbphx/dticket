// After an opening: the session's customers in call order. Reads waitingroom.waiting_room_ticket (seq per customer)
// from the waiting room's database (pg-wrcat of COMPOSE_PROJECT, default dticket-full) and joins it with a tokens file → [{c, t, s}] sorted by seq (calling.js walks it in
// order, so its buyers are the ones the queue calls next).
//   node ordered.mjs <sessionId> <tokens.json> <out.json>
import { readFileSync, writeFileSync } from 'node:fs';
import { dockerPsql } from '../../dev/servicedb.mjs';

const [sid, tokFile, out] = process.argv.slice(2);
if (!/^[0-9a-f-]{36}$/.test(sid ?? '')) throw new Error('usage: node ordered.mjs <sessionId> <tokens.json> <out.json>');
const tok = new Map(JSON.parse(readFileSync(tokFile, 'utf8')).map((x) => [x.c, x.t]));
const rows = dockerPsql('waitingroom', `select customer_id, seq from waitingroom.waiting_room_ticket where session_id='${sid}' and seq is not null order by seq`)
  .map((l) => l.split(' '));
const res = [];
for (const [c, s] of rows) if (tok.has(c)) res.push({ c, t: tok.get(c), s: Number(s) });
writeFileSync(out, JSON.stringify(res));
console.log(`ordered: ${res.length} of ${rows.length} numbered customers have a token → ${out}`);
