import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { test } from 'node:test';
import { checkServer, checkVersion } from './check-deployment.mjs';

test('the deployment version check recognizes a raw commit ID', () => {
  const head = execFileSync('git', ['rev-parse', '--short', 'HEAD'], {
    cwd: import.meta.dirname,
    encoding: 'utf8',
  }).trim();
  assert.equal(checkVersion(head, true), `version ${head}, up to date`);
  assert.throws(() => checkVersion('unknown', true), /not a commit in this checkout/u);
});

test('the live check only skips matchmaking after success on the same server start', async (t) => {
  let startTime = '2026-01-01T00:00:00Z';
  let codeAvailable = false;
  let securityPublished = true;
  let lobbyRequests = 0;
  let codeRequests = 0;
  let lobbyPorts = [];
  const searches = new Map();
  const server = createServer(async (req, res) => {
    const json = (data) => res.end(JSON.stringify(data));
    if (req.url === '/health') {
      return json({
        status: 'ok',
        start_time: startTime,
        version: 'test',
        lobbies_created: 12,
        successful_matches: 20,
      });
    }
    if (req.url === '/events') return json({ events: [] });
    if (req.url === '/.well-known/security.txt') {
      if (!securityPublished) {
        res.statusCode = 404;
        return res.end();
      }
      const expiry = new Date(Date.now() + 60 * 86_400_000);
      return res.end(`Contact: mailto:test@example.com\nExpires: ${expiry.toISOString()}\n`);
    }
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const request = JSON.parse(Buffer.concat(chunks).toString());
    if (req.method === 'DELETE') {
      if (req.url.includes('/lobbies/'))
        lobbyPorts = lobbyPorts.filter((port) => port !== request.port);
      return res.end();
    }
    if (req.url.includes('/lobbies/')) {
      lobbyRequests++;
      lobbyPorts.push(request.port);
      const members = lobbyPorts.map((port) => ({ endpoints: [{ port }] }));
      return json({ token: 'test', lobby: { members } });
    }
    if (request.queue === 'code') {
      codeRequests++;
      if (!codeAvailable) {
        res.statusCode = 503;
        return res.end('Match by Code unavailable');
      }
    }
    const search = searches.get(request.peer_version) ?? [];
    const index = search.indexOf(request.port);
    if (index === -1) search.push(request.port);
    searches.set(request.peer_version, search);
    if (search.length === 1) return json({ status: 'waiting', token: 'test' });
    const peerPort = search.find((port) => port !== request.port);
    return json({
      status: 'matched',
      token: 'test',
      match: {
        id: request.peer_version,
        role: index === 0 ? 'host' : 'client',
        peer: { endpoints: [{ port: peerPort }] },
      },
    });
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => server.close());
  const url = `http://127.0.0.1:${server.address().port}`;

  await assert.rejects(checkServer(url, {}), /Match by Code unavailable/u);
  await assert.rejects(checkServer(url, {}), /Match by Code unavailable/u);
  assert.equal(codeRequests, 2);

  codeAvailable = true;
  const { observed } = await checkServer(url, {});
  assert.equal(lobbyRequests, 6);
  await checkServer(url, { previous: observed });
  assert.equal(lobbyRequests, 6);

  startTime = '2026-01-02T00:00:00Z';
  await checkServer(url, { previous: observed });
  assert.equal(lobbyRequests, 8);

  securityPublished = false;
  await assert.rejects(checkServer(url, { previous: observed }), /security\.txt disappeared/u);
});
