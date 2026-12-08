// A session ends once its person stops using it, and the page's own polling is not use. This reports
// what the person does to /auth/activity, at most every half minute, once the page has been told that
// somebody is signed in: at this machine without sign-in there is no session to keep.
(function () {
    var EVERY = 30 * 1000;
    var started = false;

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

    function start() {
        if (started) return;
        started = true;
        var report = reporter(function () {
            fetch('auth/activity', { method: 'POST', credentials: 'same-origin' }).catch(function () {});
        }, Date.now);
        ['pointerdown', 'keydown', 'wheel'].forEach(function (type) {
            window.addEventListener(type, report, { capture: true, passive: true });
        });
    }

    window.abomActivity = { reporter: reporter, start: start };
})();
