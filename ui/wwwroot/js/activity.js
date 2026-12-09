// A session ends once its person stops using it, and the page's own polling is not use. This reports
// what the person does to /auth/activity, at most every half minute, once the page has been told that
// somebody is signed in: at this machine without sign-in there is no session to keep.
(function () {
    var EVERY = 30 * 1000;
    var started = false;
    // While the page asks whether anybody is still there, only its answer is use.
    var asking = false;
    // Keys that only change another, pressed alone as a shortcut to the browser or the system begins.
    var MODIFIERS = {
        Alt: 1, AltGraph: 1, CapsLock: 1, Control: 1, Fn: 1, FnLock: 1, Hyper: 1, Meta: 1, NumLock: 1,
        OS: 1, ScrollLock: 1, Shift: 1, Super: 1, Symbol: 1, SymbolLock: 1
    };

    // A report of one input: posted unless another was within the last half minute.
    function reporter(post, now) {
        var last = -Infinity;
        return function () {
            var at = now();
            if (at - last < EVERY) return;
            last = at;
            post();
        };
    }

    // Whether a key press is use of the page: not a modifier on its own, and not a chord with Command
    // or Control, which belongs to the browser or the system, unless AltGr is typing a character.
    function typed(e) {
        if (!e || e.key === undefined) return true;
        if (MODIFIERS[e.key]) return false;
        var altGraph = typeof e.getModifierState === 'function' && e.getModifierState('AltGraph');
        return altGraph || !(e.metaKey || e.ctrlKey);
    }

    function start() {
        if (started) return;
        started = true;
        var report = reporter(function () {
            fetch('auth/activity', { method: 'POST', credentials: 'same-origin' }).catch(function () {});
        }, Date.now);
        var use = function () { if (!asking) report(); };
        var options = { capture: true, passive: true };
        window.addEventListener('pointerdown', use, options);
        window.addEventListener('keydown', function (e) { if (typed(e)) use(); }, options);
        window.addEventListener('wheel', use, options);
    }

    window.abomActivity = { reporter: reporter, start: start, asking: function (on) { asking = !!on; } };
})();
