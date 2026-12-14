using Abom.WebAssembly.Models;

namespace Abom.WebAssembly.Services;

/// <summary>Who you are and what your role allows, from <c>/api/me</c>, so a disallowed control is offered disabled.</summary>
public sealed class RoleService
{
    private readonly SharedRead<Me> _me;

    public RoleService(AbomApi api, ControlAnswers answers)
    {
        _me = new(() => api.ReadMeAsync());
        answers.Answered += () => _ = RefreshAsync();
    }

    /// <summary>
    /// Raised when who you are, or what your role allows, has changed since it was read: including
    /// when it could no longer be read after it had been, and when it is read again after a failure.
    /// </summary>
    public event Action? Changed;

    // The newest read failed, so the next that answers is news to whatever showed the failure.
    private bool _unread;

    /// <summary>Who is asking, or null when it could not be read, which says nothing either way.</summary>
    public async Task<Me?> MeAsync() => Settle(await _me.ReadAsync(), changed: false);

    /// <summary>
    /// Reads who you are again, telling whatever shows it where that changed. A control may have read
    /// your role again, and so may any read since reads re-check a role: asked now, ABOM answers with
    /// the role it decides under. Null when it could not be read.
    /// </summary>
    public async Task<Me?> RefreshAsync()
    {
        var before = _me.Value;
        var after = await _me.RefreshAsync();
        return Settle(after, changed: after is not null && !Same(before, after));
    }

    // Raised once whichever caller sees it first: who you are lost after it was known, or read again
    // after a failure.
    private Me? Settle(Me? me, bool changed)
    {
        if (me is null)
        {
            changed |= !_unread && _me.Value is not null;
            _unread = true;
        }
        else if (_unread)
        {
            _unread = false;
            changed = true;
        }
        if (changed)
        {
            Changed?.Invoke();
        }
        return me;
    }

    private const string Lost = "ABOM could not say who you are after your last change, so this waits until it can. Press Try again above the page.";

    private static bool Same(Me? a, Me? b) =>
        a is not null && b is not null && a.Mode == b.Mode && a.User?.Role == b.User?.Role && a.May.SequenceEqual(b.May);

    /// <summary>
    /// Why <paramref name="operation"/> is not offered, or null. Before who you are has ever been read
    /// it is offered, since the server still decides and no page is drawn yet; once read, a read that
    /// then fails refuses it, since the change you just made may have changed your role.
    /// </summary>
    public async Task<string?> RefusalAsync(string operation)
    {
        var me = await MeAsync();
        if (me is null)
        {
            return _me.Value is null ? null : Lost;
        }
        if (me.May.Contains(operation))
        {
            return null;
        }
        var needs = me.Needs.TryGetValue(operation, out var role) ? $"the {role} role" : "a role you do not hold";
        return $"This needs {needs}; ask an administrator to assign it.";
    }
}
