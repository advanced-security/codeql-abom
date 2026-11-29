using Abom.WebAssembly.Models;

namespace Abom.WebAssembly.Services;

/// <summary>Who gh or the App says you are, and what you declared, each read once for every surface.</summary>
public sealed class AccountService
{
    private readonly SharedRead<AccountIdentity> _identity;
    private readonly SharedRead<IReadOnlyList<DeclaredAccount>> _declared;

    public AccountService(AbomApi api)
    {
        _identity = new(() => api.GetAccountsAsync());
        _declared = new(() => api.ReadOwnedScopeAsync());
        _identity.Changed += () => Changed?.Invoke();
        _declared.Changed += () => Changed?.Invoke();
    }

    public event Action? Changed;

    private static readonly AccountIdentity Unverified = new();

    /// <summary>The identity on record; unverified until it has been read.</summary>
    public AccountIdentity Identity => _identity.Value ?? Unverified;

    /// <summary>Whether the identity on record has been read, as opposed to one nobody verified.</summary>
    public bool IdentityRead => _identity.Value is not null;

    /// <summary>Null until the declaration has been read, so not read and none declared stay distinct.</summary>
    public IReadOnlyList<DeclaredAccount>? Declared => _declared.Value;

    /// <summary>False when nothing is declared and enabled, which is what stops discovery.</summary>
    public bool ScopeDeclared => Declared?.Any(a => a.Enabled) == true;

    public Task EnsureLoadedAsync() => Task.WhenAll(_identity.ReadAsync(), _declared.ReadAsync());

    public Task ReloadScopeAsync() => _declared.RefreshAsync();

    /// <summary>Keeps the identity a check with gh or the App answered.</summary>
    public void Adopt(AccountIdentity identity)
    {
        CheckAttempted = true;
        _identity.Adopt(identity);
    }

    /// <summary>Whether gh was asked this visit, so a broken gh is asked once rather than on every arrival.</summary>
    public bool CheckAttempted { get; set; }

    /// <summary>Who a listing reads as, said the way you can check it: the App's installation or your gh token.</summary>
    public string Through => Identity.ByApp ? "through the App's installation" : "with your gh token";

    public string SeenThrough => Identity.ByApp ? "as the App's installation sees them" : "as your gh token sees them";

    /// <summary>True when no verification has ever been recorded, as opposed to one that failed.</summary>
    public bool NothingOnRecord => IdentityRead && Identity.VerifiedAt is null && !Identity.Authenticated;

    /// <summary>Whether an enabled declaration names the account, whole or in part; which repositories are yours, the server decides.</summary>
    public bool IsDeclared(string? scopeKey)
    {
        if (string.IsNullOrEmpty(scopeKey)) return false;
        var slash = scopeKey.IndexOf('/');
        var owner = slash < 0 ? scopeKey : scopeKey[..slash];
        return Declared?.Any(a => a.Enabled && string.Equals(a.Owner, owner, StringComparison.OrdinalIgnoreCase)) == true;
    }

    /// <summary>Whether the account is declared only in part: named repositories or property scopes.</summary>
    public bool IsDeclaredInPart(string owner) =>
        Declared?.FirstOrDefault(a => string.Equals(a.Owner, owner, StringComparison.OrdinalIgnoreCase))
            is { IncludesOnly: true };
}
