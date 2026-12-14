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

// A shortcut to the browser or the system is not use of ABOM: a modifier pressed on its own, as a
// screenshot or an app switch begins, nor a chord with Command or Control. Typing is, including a
// character AltGr makes, which a browser reports with Control held.
test('a modifier alone, or a shortcut to the browser or the system, is not use', () => {
    const { activity, listeners, posts } = load();
    activity.start();
    const key = listeners.find((l) => l.type === 'keydown').fn;
    const press = (key, held = {}) => ({ key, getModifierState: (m) => m === 'AltGraph' && !!held.altGraph, ...held });

    for (const alone of ['Meta', 'Shift', 'Control', 'Alt', 'AltGraph', 'CapsLock', 'Fn', 'OS', 'Hyper', 'Super']) {
        key(press(alone));
    }
    key(press('4', { metaKey: true, shiftKey: true }));
    key(press('Tab', { ctrlKey: true }));
    assert.deepEqual(posts, [], 'a shortcut was reported as use');

    key(press('@', { ctrlKey: true, altKey: true, altGraph: true }));
    assert.deepEqual(posts, ['POST auth/activity'], 'a character typed with AltGr was not use');
});

// While the page asks whether anybody is still there, the question is answered by its buttons
// alone: a stray press, scroll or key would otherwise answer it for somebody who is not there.
test('while the page asks whether anybody is there, nothing else is use', () => {
    const { activity, listeners, posts } = load();
    activity.start();
    activity.asking(true);
    for (const l of listeners) l.fn({ key: 'a', getModifierState: () => false });
    assert.deepEqual(posts, [], 'input while asking was reported as use');

    activity.asking(false);
    listeners.find((l) => l.type === 'pointerdown').fn({});
    assert.deepEqual(posts, ['POST auth/activity']);
});
