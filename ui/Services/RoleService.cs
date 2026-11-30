using Abom.WebAssembly.Models;

namespace Abom.WebAssembly.Services;

/// <summary>Who you are and what your role allows, from <c>/api/me</c>, so a disallowed control is offered disabled.</summary>
public sealed class RoleService
{
    private readonly SharedRead<Me> _me;

    public RoleService(AbomApi api, ControlAnswers answers)
    {
        _me = new(() => api.ReadMeAsync());
        answers.Answered += () => _ = RereadAsync();
    }

    /// <summary>
    /// Raised when who you are, or what your role allows, has changed since it was read: including
    /// when it could not be read after a control, and when it is read again after that.
    /// </summary>
    public event Action? Changed;

    // The newest read failed, so the next that answers is news to whatever showed the failure.
    private bool _unread;

    /// <summary>Who is asking, or null when it could not be read, which says nothing either way.</summary>
    public async Task<Me?> MeAsync()
    {
        var me = await _me.ReadAsync();
        if (me is null)
        {
            _unread = true;
        }
        else if (_unread)
        {
            _unread = false;
            Changed?.Invoke();
        }
        return me;
    }

    // A control may have read your role again; asked now, ABOM answers with the role it decided under.
    private async Task RereadAsync()
    {
        var before = _me.Value;
        var after = await _me.RefreshAsync();
        if (after is null)
        {
            if (!_unread)
            {
                _unread = true;
                Changed?.Invoke();
            }
            return;
        }
        var recovered = _unread;
        _unread = false;
        if (recovered || !Same(before, after))
        {
            Changed?.Invoke();
        }
    }

    private static bool Same(Me? a, Me? b) =>
        a is not null && b is not null && a.Mode == b.Mode && a.User?.Role == b.User?.Role && a.May.SequenceEqual(b.May);

    /// <summary>Why <paramref name="operation"/> is not offered, or null; offered when <c>/api/me</c> is unread, since the server still decides.</summary>
    public async Task<string?> RefusalAsync(string operation)
    {
        if (await MeAsync() is not { } me || me.May.Contains(operation))
        {
            return null;
        }
        var needs = me.Needs.TryGetValue(operation, out var role) ? $"the {role} role" : "a role you do not hold";
        return $"This needs {needs}; ask an administrator to assign it.";
    }
}
