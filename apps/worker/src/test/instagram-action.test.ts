import assert from 'node:assert/strict';
import { after, before, test, type TestContext } from 'node:test';

import { chromium, type Browser } from 'playwright';

import { instagramPostUrl, runAction } from '../platforms/dom.js';
import { instagramAdapter } from '../platforms/instagram.js';
import type { ActionJob } from '../types.js';

const ORIGIN = 'https://www.instagram.com';
const POST = `${ORIGIN}/p/abc123/`;
const TEXT = 'a fixture comment';

function job(overrides: Partial<ActionJob> = {}): ActionJob {
  return {
    id: 'local-job',
    accountId: 'local-account',
    platform: 'instagram',
    action: 'comment',
    targetUrl: POST,
    text: TEXT,
    attempt: 1,
    ...overrides,
  };
}

test('Instagram URL normalization rewrites only bare Instagram Reel post permalinks', () => {
  assert.equal(instagramPostUrl(`${ORIGIN}/reels/Ab_C-1/?igsh=hello#details`), `${ORIGIN}/p/Ab_C-1/?igsh=hello#details`);
  assert.equal(instagramPostUrl(`${ORIGIN}/reel/Ab_C-1`), `${ORIGIN}/p/Ab_C-1`);
  for (const url of [
    `${ORIGIN}/reel/abc123/c/17890/`,
    `${ORIGIN}/reels/abc123/c/17890/?igsh=hello`,
    `${ORIGIN}/reels/`,
    `${ORIGIN}/accounts/login/?next=/reel/abc123/`,
    POST,
    'https://instagram.com.example/reel/abc123/',
    'https://www.threads.net/reel/abc123/',
  ]) {
    assert.equal(instagramPostUrl(url), url);
  }
});

let browser: Browser | undefined;
before(async () => {
  try {
    browser = await chromium.launch();
  } catch (error) {
    // Keep the unit suite runnable on machines without Chromium.
    if (!/Executable doesn't exist/.test(String(error)) || process.env.SMM_REQUIRE_PLAYWRIGHT === '1') {
      throw error;
    }
  }
});
after(async () => browser?.close());

async function fixture(t: TestContext, html: (path: string, navigation: number) => string) {
  if (!browser) {
    t.skip('Playwright Chromium is not installed');
    return;
  }
  const context = await browser.newContext({ serviceWorkers: 'block' });
  t.after(() => context.close());
  const navigations: string[] = [];
  const served: string[] = [];
  const failed: string[] = [];
  const submissions: string[] = [];
  await context.exposeBinding('recordSubmission', (_source, value: string) => submissions.push(value));
  context.on('requestfailed', (request) => failed.push(request.resourceType()));
  await context.route('**/*', async (route) => {
    const path = new URL(route.request().url()).pathname;
    served.push(path);
    if (!route.request().isNavigationRequest()) {
      await route.fulfill({ status: 200, body: 'fixture asset' });
      return;
    }
    navigations.push(path);
    await route.fulfill({ status: 200, contentType: 'text/html', body: html(path, navigations.length) });
  });
  return { context, navigations, served, failed, submissions };
}

const form = `
  <form id="comment">
    <input placeholder="Tambahkan komentar…">
    <button type="button" id="send"><span>Kirim</span></button>
  </form>
  <section id="feed"></section>
`;
const record = `
  const form = document.querySelector('#comment');
  const box = form.querySelector('input');
  const feed = document.querySelector('#feed');
  const show = (value) => {
    const comment = document.createElement('p');
    comment.textContent = value;
    feed.append(comment);
  };
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    window.recordSubmission('keyboard:' + box.value);
  });
`;

test('Instagram adapter writes once using the localized control beside the post composer', async (t) => {
  const f = await fixture(t, () => `
    <main>
      <div role="dialog" aria-label="Share">
        <textarea aria-label="Add a comment"></textarea>
        <button onclick="window.recordSubmission('share')">Kirim</button>
      </div>
      <article>
        <h1>${TEXT}</h1>
        <button onclick="window.recordSubmission('unrelated')">Kirim</button>
        <video preload="auto" src="/stream.mp4"></video>
        <img src="/thumbnail.png">
        ${form}
      </article>
    </main>
    <script>
      ${record}
      fetch('/hydrate');
      document.querySelector('#send').onclick = async () => {
        const value = box.value;
        await window.recordSubmission(value);
        box.value = '';
        show(value);
      };
    </script>
  `);
  if (!f) return;

  const result = await instagramAdapter.comment(f.context, job({ targetUrl: `${ORIGIN}/reel/abc123/` }));
  assert.equal(result.ok, true, result.error);
  assert.deepEqual(f.navigations, ['/p/abc123/']);
  assert.deepEqual(f.submissions, [TEXT]);
  assert.ok(f.served.includes('/thumbnail.png'));
  assert.ok(f.served.includes('/hydrate'));
  assert.ok(f.failed.includes('media'));
  assert.ok(!f.served.includes('/stream.mp4'));
  assert.equal(f.context.pages().length, 0);
});

test('Instagram uses a contenteditable only in the Reel comments dialog', async (t) => {
  const f = await fixture(t, () => `
    <main>
      <article>
        <button aria-label="Komentari" onclick="document.querySelector('#comments').hidden = false">Open</button>
      </article>
      <div role="dialog" aria-label="Messages">
        <div contenteditable="true" role="textbox">Private message</div>
        <button onclick="window.recordSubmission('message')">Kirim</button>
      </div>
      <div role="dialog" id="comments" aria-label="Komentar" hidden>
        <div id="feedback">
          <div contenteditable="true" id="box" style="min-height: 1em"></div>
          <div role="button" id="send">Kirim</div>
        </div>
      </div>
    </main>
    <script>
      const input = document.querySelector('#box');
      document.querySelector('#send').onclick = async () => {
        await window.recordSubmission(input.innerText);
        const comment = document.createElement('p');
        comment.textContent = input.innerText;
        input.innerText = '';
        document.querySelector('#comments').append(comment);
      };
    </script>
  `);
  if (!f) return;

  const result = await instagramAdapter.comment(f.context, job());
  assert.equal(result.ok, true, result.error);
  assert.deepEqual(f.submissions, [TEXT]);
});

test('a cleared composer can verify after one bounded reload, without a second submit', async (t) => {
  const f = await fixture(t, (_path, navigation) => `
    <main><article>${form}</article></main>
    <script>
      ${record}
      if (${navigation} > 1) show(${JSON.stringify(TEXT)});
      document.querySelector('#send').onclick = async () => {
        await window.recordSubmission(box.value);
        box.value = '';
      };
    </script>
  `);
  if (!f) return;

  const result = await instagramAdapter.comment(f.context, job());
  assert.equal(result.ok, true, result.error);
  assert.deepEqual(f.submissions, [TEXT]);
  assert.deepEqual(f.navigations, ['/p/abc123/', '/p/abc123/']);
});

test('an Instagram retry dedupes an already rendered comment', async (t) => {
  const f = await fixture(t, () => `
    <main><article>${form}</article></main>
    <script>
      ${record}
      show(${JSON.stringify(TEXT)});
      document.querySelector('#send').onclick = () => window.recordSubmission(box.value);
    </script>
  `);
  if (!f) return;

  const result = await instagramAdapter.comment(f.context, job({ attempt: 2 }));
  assert.equal(result.ok, true, result.error);
  assert.equal(result.renderedText, TEXT);
  assert.deepEqual(f.submissions, []);
});

test('a retained draft stays on the current page and an unconfirmed write is reported as such', async (t) => {
  const f = await fixture(t, () => `
    <main><article>${form}</article></main>
    <script>
      ${record}
      document.querySelector('#send').onclick = () => window.recordSubmission(box.value);
    </script>
  `);
  if (!f) return;

  const result = await instagramAdapter.comment(f.context, job());
  assert.equal(result.ok, false);
  assert.match(result.error ?? '', /comment may already be posted/);
  assert.deepEqual(f.submissions, [TEXT]);
  assert.deepEqual(f.navigations, ['/p/abc123/']);
});

test('a Reel comment permalink is preserved for a reply', async (t) => {
  const permalink = '/reel/abc123/c/17/';
  const f = await fixture(t, () => `
    <main>
      <div role="dialog" aria-label="Messages">
        <button onclick="window.recordSubmission('message reply')">Balas</button>
      </div>
      <article>
      <button id="reply">Balas</button>
      ${form}
    </article></main>
    <script>
      ${record}
      document.querySelector('#reply').onclick = () => { box.value = '@local'; };
      document.querySelector('#send').onclick = async () => {
        await window.recordSubmission(box.value);
        show(box.value);
        box.value = '';
      };
    </script>
  `);
  if (!f) return;

  const result = await instagramAdapter.replyComment(f.context, job({
    action: 'reply_comment',
    targetUrl: `${ORIGIN}${permalink}`,
    expectedMention: 'local',
  }));
  assert.equal(result.ok, true, result.error);
  assert.deepEqual(f.submissions, [`@local ${TEXT}`]);
  assert.deepEqual(f.navigations, [permalink]);
});

test('an Instagram comment permalink that resolves to a different comment stops before actions', async (t) => {
  const f = await fixture(t, () => `
    <main><article>${form}</article></main>
    <script>history.replaceState(null, '', '/p/abc123/c/170/');</script>
  `);
  if (!f) return;
  let ran = false;
  const result = await runAction(f.context, 'instagram', job({
    action: 'reply_comment',
    targetUrl: `${POST}c/17/`,
  }), async () => {
    ran = true;
    return { ok: true };
  });
  assert.equal(result.ok, false);
  assert.match(result.error ?? '', /requested Instagram permalink did not open/);
  assert.equal(ran, false);
});

test('the login form appearing after DOMContentLoaded is classified as authentication', async (t) => {
  const f = await fixture(t, () => `
    <div id="shell">Instagram</div>
    <script>setTimeout(() => {
      document.querySelector('#shell').innerHTML = '<input name="username"><input name="password" type="password">';
    }, 300);</script>
  `);
  if (!f) return;
  const result = await runAction(f.context, 'instagram', job(), async () => {
    assert.fail('the action must not run on the login wall');
  });
  assert.match(result.error ?? '', /login required/);
});

test('a persistent Instagram splash screen fails without running the action', async (t) => {
  const f = await fixture(t, () => '<div>Instagram</div>');
  if (!f) return;
  const result = await runAction(f.context, 'instagram', job(), async () => {
    assert.fail('the action must not run on an unhydrated page');
  });
  assert.match(result.error ?? '', /timeout: page stuck on splash screen/);
  assert.equal(f.context.pages().length, 0);
});
