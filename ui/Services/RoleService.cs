using Abom.WebAssembly.Models;

namespace Abom.WebAssembly.Services;

/// <summary>Who you are and what your role allows, from <c>/api/me</c>, so a disallowed control is offered disabled.</summary>
public sealed class RoleService(AbomApi api)
{
    private readonly SharedRead<Me> _me = new(() => api.ReadMeAsync());

    /// <summary>Who is asking, or null when it could not be read, which says nothing either way.</summary>
    public Task<Me?> MeAsync() => _me.ReadAsync();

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
