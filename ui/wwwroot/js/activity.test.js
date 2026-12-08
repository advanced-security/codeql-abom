import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

// activity.js is a plain script, like theme.js: index.html loads it before Blazor exists and it
// publishes onto window. Evaluating the source is the only way to reach it from here.
function load() {
    const listeners = [];
    const posts = [];
    const window = { addEventListener: (type, fn, options) => listeners.push({ type, fn, options }) };
    const fetch = (url, init) => {
        posts.push(`${init.method} ${url}`);
        return Promise.resolve({ status: 204 });
    };
    const source = readFileSync(fileURLToPath(new URL('./activity.js', import.meta.url)), 'utf8');
    new Function('window', 'fetch', source)(window, fetch);
    return { activity: window.abomActivity, listeners, posts };
}

test('what the person does is reported at most every half minute', () => {
    const { activity } = load();
    let now = 0;
    let reported = 0;
    const report = activity.reporter(() => reported++, () => now);

    report();
    now = 29_999;
    report();
    assert.equal(reported, 1);
    now = 30_000;
    report();
    assert.equal(reported, 2);
});

test('nothing is reported until the page is told somebody is signed in', () => {
    const { activity, listeners, posts } = load();
    assert.deepEqual(listeners, []);

    activity.start();
    activity.start();
    assert.deepEqual(listeners.map((l) => l.type).sort(), ['keydown', 'pointerdown', 'wheel']);
    assert.ok(listeners.every((l) => l.options.passive && l.options.capture),
        'a listener could hold up the input it watches');
    listeners[0].fn();
    listeners[1].fn();
    assert.deepEqual(posts, ['POST auth/activity']);
});
