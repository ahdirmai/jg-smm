import assert from 'node:assert/strict';
import { test } from 'node:test';

import {
  loadConfig,
  parseNovncUrl,
  parsePlatforms,
  parsePositiveInt,
  parseProxy,
} from '../core/config.js';
import { computeJitter } from '../core/controller.js';
import {
  automatedPlatforms,
  getAdapter,
  isFullyAutomated,
  supportedPlatforms,
} from '../platforms/registry.js';
import {
  canonicalYouTubeUrl,
  COMMENT_SUBMIT_SELECTOR,
  extractYouTubeNodeText,
  normaliseYouTubeText,
  SHORTS_COMMENTS_BUTTON_SELECTOR,
  type YouTubeTextNode,
} from '../platforms/youtube.js';

test('parsePlatforms filters unknown values and falls back on empty', () => {
  assert.deepEqual(parsePlatforms('instagram,threads', []), ['instagram', 'threads']);
  assert.deepEqual(parsePlatforms('instagram,nope', []), ['instagram']);
  assert.deepEqual(parsePlatforms('', ['threads']), ['threads']);
  assert.deepEqual(parsePlatforms(undefined, ['threads']), ['threads']);
  assert.deepEqual(parsePlatforms('nope,nada', ['instagram']), ['instagram']);
});

test('parsePositiveInt accepts positives, rejects junk', () => {
  assert.equal(parsePositiveInt('30', 10), 30);
  assert.equal(parsePositiveInt('0', 10), 10);
  assert.equal(parsePositiveInt('-5', 10), 10);
  assert.equal(parsePositiveInt('abc', 10), 10);
  assert.equal(parsePositiveInt(undefined, 10), 10);
});

test('loadConfig applies defaults and trims the API url', () => {
  const cfg = loadConfig({
    WORKER_ID: ' worker-1 ',
    API_URL: 'http://api:8080/',
    ACTION_DRY_RUN: 'false',
  });
  assert.equal(cfg.workerId, 'worker-1');
  assert.equal(cfg.apiUrl, 'http://api:8080');
  assert.equal(cfg.dryRun, false);
  assert.equal(cfg.heartbeatIntervalSec, 30);
  assert.deepEqual(cfg.platforms, ['instagram', 'threads']);
});

test('parseNovncUrl resolves the live view URL or null when unpublished', () => {
  // Nothing configured: the live view is not published, so the value is null
  // and the dashboard hides the modal instead of linking to a dead URL.
  assert.equal(parseNovncUrl({}), null);
  assert.equal(parseNovncUrl({ NOVNC_BASE_URL: '' }), null);

  // A full URL wins and is trailing-slash normalised.
  assert.equal(parseNovncUrl({ NOVNC_URL: 'http://localhost:6080/' }), 'http://localhost:6080');

  // Base + port compose; an invalid port falls back to 6080.
  assert.equal(
    parseNovncUrl({ NOVNC_BASE_URL: 'http://worker-1/', NOVNC_PORT: '16080' }),
    'http://worker-1:16080',
  );
  assert.equal(
    parseNovncUrl({ NOVNC_BASE_URL: 'http://worker-1', NOVNC_PORT: 'junk' }),
    'http://worker-1:6080',
  );
});

test('parseProxy resolves the egress, defaulting to direct dial', () => {
  // No PROXY_URL is the local single-host case and must stay the default:
  // demanding a proxy would break every dev stack.
  assert.deepEqual(parseProxy({}), { proxyUrl: null, proxyAuth: null });
  assert.deepEqual(parseProxy({ PROXY_URL: '  ' }), { proxyUrl: null, proxyAuth: null });

  // A bare URL with no credentials is an open / IP-allowlisted pool.
  assert.deepEqual(parseProxy({ PROXY_URL: 'socks5://gate.example.com:1080' }), {
    proxyUrl: 'socks5://gate.example.com:1080',
    proxyAuth: null,
  });

  // Credentials are carried separately so the password never has to be
  // escaped into the URL (where it would also be logged).
  assert.deepEqual(
    parseProxy({
      PROXY_URL: 'http://gate.example.com:8080',
      PROXY_USERNAME: 'pooluser',
      PROXY_PASSWORD: 'poolpass',
    }),
    {
      proxyUrl: 'http://gate.example.com:8080',
      proxyAuth: { username: 'pooluser', password: 'poolpass' },
    },
  );
});

test('parseProxy refuses a half-configured or unusable proxy', () => {
  // Half a credential would 407 every request; better to dial direct and say
  // nothing than to route into a guaranteed failure.
  assert.deepEqual(parseProxy({ PROXY_URL: 'http://gate.example.com:8080', PROXY_USERNAME: 'u' }), {
    proxyUrl: null,
    proxyAuth: null,
  });
  assert.deepEqual(parseProxy({ PROXY_URL: 'http://gate.example.com:8080', PROXY_PASSWORD: 'p' }), {
    proxyUrl: null,
    proxyAuth: null,
  });

  // A malformed URL or an unsupported scheme routes nowhere: refuse it rather
  // than hand Playwright something that silently dials direct.
  assert.deepEqual(parseProxy({ PROXY_URL: 'not a url' }), { proxyUrl: null, proxyAuth: null });
  assert.deepEqual(parseProxy({ PROXY_URL: 'ftp://gate.example.com:21' }), {
    proxyUrl: null,
    proxyAuth: null,
  });
});

test('computeJitter stays within the range and is injectable', () => {
  assert.equal(
    computeJitter([30_000, 90_000], () => 0),
    30_000,
  );
  assert.equal(
    computeJitter([30_000, 90_000], () => 1),
    90_000,
  );
  assert.equal(
    computeJitter([0, 100], () => 0.5),
    50,
  );
});

test('loadConfig applies local defaults when environment is empty', () => {
  const cfg = loadConfig({});
  assert.equal(cfg.workerId, 'worker-local');
  assert.equal(cfg.apiUrl, 'http://api:8080');
  assert.equal(cfg.dryRun, true);
  assert.equal(cfg.heartbeatIntervalSec, 30);
  assert.deepEqual(cfg.platforms, ['instagram', 'threads']);
});

test('registry resolves an adapter for all seven platforms', () => {
  assert.equal(getAdapter('instagram')?.platform, 'instagram');
  assert.equal(getAdapter('threads')?.platform, 'threads');
  // The five non-MVP platforms are now registered (OTP-capable stubs), not
  // undefined — so the operator login/2FA flow works uniformly.
  assert.equal(getAdapter('facebook')?.platform, 'facebook');
  assert.equal(getAdapter('linkedin')?.platform, 'linkedin');
  assert.equal(getAdapter('x')?.platform, 'x');
  assert.equal(getAdapter('youtube')?.platform, 'youtube');
  assert.equal(getAdapter('tiktok')?.platform, 'tiktok');
  assert.deepEqual(
    supportedPlatforms().sort(),
    ['facebook', 'instagram', 'linkedin', 'threads', 'tiktok', 'x', 'youtube'],
  );
});

test('only Instagram and Threads are flagged fully automated; the rest are stubs', () => {
  assert.equal(isFullyAutomated('instagram'), true);
  assert.equal(isFullyAutomated('threads'), true);
  assert.equal(isFullyAutomated('tiktok'), false);
  assert.deepEqual(automatedPlatforms().sort(), ['instagram', 'threads']);
});

test('every adapter exposes the OTP-over-web contract', () => {
  for (const platform of supportedPlatforms()) {
    const adapter = getAdapter(platform);
    assert.ok(adapter, `${platform} has an adapter`);
    // A real login URL, at least one proof cookie, a 2FA selector, and the two
    // detect/submit methods — the surface the operator auth flow depends on.
    assert.match(adapter.loginUrl, /^https:\/\//, `${platform} has an https login URL`);
    assert.ok(adapter.sessionCookies.length > 0, `${platform} names proof cookies`);
    assert.ok(adapter.otpFieldSelector.length > 0, `${platform} pins a 2FA selector`);
    assert.equal(typeof adapter.detectAuthInput, 'function');
    assert.equal(typeof adapter.submitAuthInput, 'function');
  }
});

test('the five stub adapters report an honest not-implemented failure', async () => {
  const fakeCtx = {} as never;
  const fakeJob = { text: 'hi' } as never;
  for (const platform of ['facebook', 'linkedin', 'x', 'youtube', 'tiktok'] as const) {
    const adapter = getAdapter(platform);
    assert.ok(adapter);
    const login = await adapter.login(fakeCtx, { username: 'u', password: 'p' });
    assert.equal(login.outcome, 'failed', `${platform} login is honestly failed`);
    const like = await adapter.like(fakeCtx, fakeJob);
    assert.equal(like.ok, false);
    assert.match(String(like.error), /not_implemented/, `${platform} like is labelled not_implemented`);
  }
});

test('canonicalYouTubeUrl rewrites youtu.be links and leaves both surfaces alone', () => {
  assert.equal(
    canonicalYouTubeUrl('https://youtu.be/CWh1yOIeL_I'),
    'https://www.youtube.com/watch?v=CWh1yOIeL_I',
  );
  // Extra params survive; `v` is set explicitly.
  assert.equal(
    canonicalYouTubeUrl('https://youtu.be/CWh1yOIeL_I?t=30'),
    'https://www.youtube.com/watch?t=30&v=CWh1yOIeL_I',
  );
  assert.equal(
    canonicalYouTubeUrl('https://youtube.com/shorts/RyNumF4OEUk?feature=share'),
    'https://youtube.com/shorts/RyNumF4OEUk?feature=share',
  );
  assert.equal(
    canonicalYouTubeUrl('https://www.youtube.com/watch?v=CWh1yOIeL_I'),
    'https://www.youtube.com/watch?v=CWh1yOIeL_I',
  );
  assert.equal(canonicalYouTubeUrl('not a url'), 'not a url');
});

test('YouTube Shorts selectors cover both English and Indonesian (id-ID) UI labels', () => {
  assert.match(SHORTS_COMMENTS_BUTTON_SELECTOR, /comment/i);
  assert.match(SHORTS_COMMENTS_BUTTON_SELECTOR, /komentar/i);
  assert.match(SHORTS_COMMENTS_BUTTON_SELECTOR, /#comments-button/);
  assert.match(COMMENT_SUBMIT_SELECTOR, /#submit-button/);
  assert.match(COMMENT_SUBMIT_SELECTOR, /Comment/);
  assert.match(COMMENT_SUBMIT_SELECTOR, /Komentar/);
});

test('extractYouTubeNodeText preserves inline emoji <img alt> elements and normalises variation/zero-width chars', () => {
  const txt = (v: string): YouTubeTextNode => ({ nodeType: 3, nodeValue: v });
  const img = (alt: string): YouTubeTextNode => ({
    nodeType: 1,
    tagName: 'IMG',
    getAttribute: (name) => (name === 'alt' ? alt : null),
  });
  const el = (tagName: string, childNodes: YouTubeTextNode[]): YouTubeTextNode => ({
    nodeType: 1,
    tagName,
    childNodes,
  });

  // Matches YouTube's live `#content-text` DOM: emojis become `<img alt="...">`.
  const rendered = el('SPAN', [
    txt('Wah ini inovasi yang beneran kepake, bukan cuma teori doang '),
    el('SPAN', [img('⚡')]),
    el('SPAN', [img('🔋')]),
    el('SPAN', [img('🚗')]),
  ]);
  assert.equal(
    normaliseYouTubeText(extractYouTubeNodeText(rendered)),
    normaliseYouTubeText('Wah ini inovasi yang beneran kepake, bukan cuma teori doang ⚡️🔋🚗'),
  );

  // Zero-width space around an emoji in `#contenteditable-root` still matches.
  const editor = el('DIV', [
    txt('Seminar kesehatan di sekolah itu langkah kecil yang dampaknya panjang \u200B'),
    img('👍'),
    el('BR', []),
  ]);
  assert.equal(
    normaliseYouTubeText(extractYouTubeNodeText(editor)),
    normaliseYouTubeText('Seminar kesehatan di sekolah itu langkah kecil yang dampaknya panjang 👍'),
  );
});
