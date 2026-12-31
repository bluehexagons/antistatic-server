// Checks a running server the way a player's game reaches it: over its public
// address, from this machine. Needs no packages.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { randomBytes, randomInt } from 'node:crypto';
import { createSocket } from 'node:dgram';
import { lookup } from 'node:dns/promises';
import { setTimeout as delay } from 'node:timers/promises';
import { parseArgs } from 'node:util';

const usage = `Usage: node scripts/check-deployment.mjs [options] [URL...]

Checks HTTPS, /health, /events, security.txt and STUN. A server that players
have not yet used since it started also has to host a lobby and make matches,
with made-up clients that cannot meet real players.

With no URL, checks the official servers and their STUN responder.

  --stun HOST:PORT  Check this STUN responder
  --exercise        Always test lobbies and matchmaking. Use it after a failed check
  --current         Fail if a server is older than this checkout's HEAD
  --help            Show this help`;

const { values: options, positionals } = parseArgs({
  allowPositionals: true,
  options: {
    stun: { type: 'string' },
    exercise: { type: 'boolean', default: false },
    current: { type: 'boolean', default: false },
    help: { type: 'boolean', default: false },
  },
});
if (options.help) {
  console.log(usage);
  process.exit();
}
const official = positionals.length === 0;
const servers = official
  ? ['https://mm0.antistaticgame.com', 'https://mm0-beta.antistaticgame.com']
  : positionals.map((url) => url.replace(/\/+$/u, ''));
const stunService = options.stun ?? (official ? 'stun.antistaticgame.com:3478' : undefined);

const requestTimeoutMs = 10_000;
// A deployment stops the server for a few seconds, perhaps during a check.
const attempts = 3;
const attemptIntervalMs = 10_000;
const securityRenewalDays = 30;

const get = (url) => fetch(url, { signal: AbortSignal.timeout(requestTimeoutMs) });

const getJSON = async (url) => {
  const response = await get(url);
  assert.equal(response.status, 200, `${url} answered ${response.status}`);
  return response.json();
};

const retry = async (action) => {
  for (let attempt = 1; ; attempt++) {
    try {
      return await action();
    } catch (error) {
      if (attempt === attempts) throw error;
      await delay(attemptIntervalMs);
    }
  }
};

const git = (...args) =>
  execFileSync('git', args, {
    cwd: import.meta.dirname,
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'ignore'],
  }).trim();

/** Commits in HEAD that a server's build lacks, or null if its commit is not in this checkout. */
const commitsBehind = (version) => {
  const revision = /-g([0-9a-f]{7,40})$/u.exec(version)?.[1] ?? `refs/tags/v${version}`;
  try {
    return Number(
      git('rev-list', '--count', `${git('rev-parse', '--verify', `${revision}^{commit}`)}..HEAD`),
    );
  } catch {
    return null;
  }
};

const checkVersion = (version) => {
  const behind = commitsBehind(version);
  const age =
    behind === null
      ? 'not a commit in this checkout'
      : behind === 0
        ? 'up to date'
        : `${behind} commit${behind === 1 ? '' : 's'} behind`;
  if (options.current) assert.equal(behind, 0, `version ${version} is ${age}`);
  return `version ${version}, ${age}`;
};

const checkSecurityTxt = async (server) => {
  const response = await get(`${server}/.well-known/security.txt`);
  if (response.status === 404) return 'no security.txt';
  assert.equal(response.status, 200, `security.txt answered ${response.status}`);
  const expires = Date.parse(/^Expires: (.+)$/mu.exec(await response.text())?.[1] ?? '');
  assert(Number.isFinite(expires), 'security.txt has no expiry');
  const days = Math.floor((expires - Date.now()) / 86_400_000);
  // Each build renews it. The server stops serving it once it expires.
  assert(
    days >= securityRenewalDays,
    `security.txt expires in ${days} days; deploy again to renew it`,
  );
  return `security.txt valid for ${days} days`;
};

// Real players have another version, so the server never matches them with these.
const identity = { client_version: '0.0.0-check', compatibility_id: 'antistatic-v1' };

const send = async (method, url, body, token) => {
  const response = await fetch(url, {
    method,
    headers: {
      'Content-Type': 'application/json',
      ...(token === undefined ? {} : { Authorization: `Bearer ${token}` }),
    },
    body: JSON.stringify({ ...identity, ...body }),
    signal: AbortSignal.timeout(requestTimeoutMs),
  });
  const text = await response.text();
  assert(
    response.ok,
    `${method} ${new URL(url).pathname} answered ${response.status}: ${text.slice(0, 200)}`,
  );
  return text === '' ? null : JSON.parse(text);
};

/** Runs every cleanup, even if some fail. Their errors matter only if the test itself passed. */
const withCleanup = async (test, cleanups) => {
  let results = [];
  try {
    await test();
  } finally {
    results = await Promise.allSettled(cleanups().map((cleanup) => cleanup()));
  }
  const failed = results.find((result) => result.status === 'rejected');
  if (failed) throw failed.reason;
};

const randomID = () => `check-${randomBytes(12).toString('hex')}`;
const ports = [45_871, 45_872];

const exerciseLobby = async (server) => {
  const url = `${server}/api/v1/lobbies/${randomID()}`;
  const members = [];
  await withCleanup(
    async () => {
      for (const port of ports) members.push({ port, ...(await send('PUT', url, { port })) });
      assert.deepEqual(
        members[1].lobby.members.map((member) => member.endpoints[0].port).toSorted(),
        ports,
        'the lobby does not hold both players',
      );
    },
    () =>
      members.map(
        ({ port, token }) =>
          () =>
            send('DELETE', url, { port }, token),
      ),
  );
};

const exerciseMatch = async (server, claims) => {
  const players = claims.map((claim, i) => ({
    url: `${server}/api/v1/matchmaking/${randomID()}`,
    claim,
    ticket: { ...claim, port: ports[i], peer_version: 'check', metadata: { character: 'Carbon' } },
  }));
  const search = async (player) => {
    const response = await send('PUT', player.url, player.ticket, player.token);
    player.token = response.token;
    return response;
  };
  const name = claims[0].match_code ? 'Match by Code' : 'Quick Play';
  await withCleanup(
    async () => {
      assert.equal((await search(players[0])).status, 'waiting', `${name}: matched too early`);
      const second = await search(players[1]);
      const first = await search(players[0]);
      const matched = first.status === 'matched' && second.status === 'matched';
      assert(matched, `${name}: two players were ${first.status} and ${second.status}`);
      assert.equal(first.match.id, second.match.id, `${name}: the players got different matches`);
      assert.deepEqual(
        [first.match.role, second.match.role].toSorted(),
        ['client', 'host'],
        `${name}: a match needs one host`,
      );
      assert.deepEqual(
        [second, first].map((response) => response.match.peer.endpoints[0].port),
        ports,
        `${name}: the players got the wrong addresses`,
      );
    },
    () =>
      players
        .filter(({ token }) => token !== undefined)
        .map(
          ({ url, claim, token }) =>
            () =>
              send('DELETE', url, claim, token),
        ),
  );
};

const randomCode = () =>
  Array.from({ length: 8 }, () => '23456789BCDFGHJKMNPQRSTVWXYZ'[randomInt(28)]).join('');

const exercise = async (server) => {
  await exerciseLobby(server);
  await exerciseMatch(
    server,
    ports.map(() => ({ queue: 'default', registration_token: randomID() })),
  );
  const [a, b] = [randomCode(), randomCode()];
  await exerciseMatch(server, [
    { queue: 'code', match_code: { self_tag: a, peer_tag: b } },
    { queue: 'code', match_code: { self_tag: b, peer_tag: a } },
  ]);
};

const checkServer = (server) => {
  let mustExercise = options.exercise;
  return retry(async () => {
    const health = await getJSON(`${server}/health`);
    assert.equal(health.status, 'ok');
    const results = [checkVersion(health.version)];
    assert(Array.isArray((await getJSON(`${server}/events`)).events), '/events lists no events');
    results.push(await checkSecurityTxt(server));
    // The counts start over with the server, so this runs once after each
    // restart. The server's own -check before a release makes the first lobby
    // and two matches. A failed attempt may leave more than that: keep trying.
    mustExercise ||= health.lobbies_created <= 1 || health.successful_matches <= 2;
    if (mustExercise) {
      await exercise(server);
      results.push('lobby, Quick Play and Match by Code work');
    }
    return results;
  });
};

const magicCookie = 0x2112a442;

/** Resolves once a STUN responder answers. */
const stunBinding = async ({ address, family, port }) => {
  const socket = createSocket(family === 6 ? 'udp6' : 'udp4');
  const request = Buffer.alloc(20);
  request.writeUInt16BE(1, 0);
  request.writeUInt32BE(magicCookie, 4);
  randomBytes(12).copy(request, 8);
  const timers = [];
  try {
    await new Promise((resolve, reject) => {
      socket.on('error', reject);
      socket.on('message', (message) => {
        // A binding success for this request that carries an address.
        const answers = message.length >= 32 && message.subarray(4, 20).equals(request.subarray(4));
        if (answers && message.readUInt16BE(0) === 0x0101) resolve();
      });
      const transmit = () => socket.send(request, port, address, (error) => error && reject(error));
      transmit();
      timers.push(
        setInterval(transmit, 1_000),
        setTimeout(() => reject(new Error(`no answer from ${address}`)), 6_000),
      );
    });
  } finally {
    timers.forEach(clearInterval);
    socket.close();
  }
};

const resolveSTUN = async (service) => {
  const split = service.lastIndexOf(':');
  const addresses = await lookup(service.slice(0, split), { all: true });
  return addresses.map((address) => ({ ...address, port: Number(service.slice(split + 1)) }));
};

/** Whether another responder, the game's own fallback, can be reached over this family. */
const networkCarriesSTUN = async (family) => {
  try {
    const addresses = await resolveSTUN('stun.cloudflare.com:3478');
    await stunBinding(addresses.find((address) => address.family === family));
    return true;
  } catch {
    return false;
  }
};

const checkSTUN = async (service) => {
  const failures = [];
  const results = await Promise.all(
    (await resolveSTUN(service)).map(async (address) => {
      try {
        await stunBinding(address);
        return `IPv${address.family} answers`;
      } catch (error) {
        failures.push(error);
        // Many networks have no IPv6. That says nothing about the server.
        if (await networkCarriesSTUN(address.family)) throw error;
        return `IPv${address.family} not checked, this network does not carry it`;
      }
    }),
  );
  if (failures.length === results.length) throw failures[0];
  return results;
};

const checks = servers.map((server) => [server, checkServer(server)]);
if (stunService !== undefined)
  checks.push([`STUN ${stunService}`, retry(() => checkSTUN(stunService))]);
await Promise.allSettled(checks.map(([, check]) => check));
for (const [name, check] of checks) {
  try {
    console.log(`ok    ${name}: ${(await check).join('; ')}`);
  } catch (error) {
    const cause = error.cause?.message ? ` (${error.cause.message})` : '';
    console.log(`FAIL  ${name}: ${error.message}${cause}`);
    process.exitCode = 1;
  }
}
