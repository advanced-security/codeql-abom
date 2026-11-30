using Abom.WebAssembly.Models;

namespace Abom.WebAssembly.Services;

/// <summary>Whether a signed decision allowed the declaration on record, read once for every surface that counts what is yours.</summary>
public sealed class DeclarationService(AbomApi api)
{
    private readonly SharedRead<ScopeDecision> _decision = new(() => api.ReadScopeDecisionAsync());

    /// <summary>Raised when the decision is read again, after a save or a confirmation.</summary>
    public event Action? Changed;

    /// <summary>The decision on record, or null when it could not be read, which says nothing either way.</summary>
    public Task<ScopeDecision?> ReadAsync() => _decision.ReadAsync();

    public async Task<ScopeDecision?> RefreshAsync()
    {
        var decision = await _decision.RefreshAsync();
        Changed?.Invoke();
        return decision;
    }

    /// <summary>Whether a declaration is on record that no signed decision, as it now reads, allowed.</summary>
    public static bool Unconfirmed(ScopeDecision? decision) =>
        decision is { State: "unsigned" or "unverified" };

    /// <summary>Whether the declaration on record is unconfirmed, read through the shared decision.</summary>
    public async Task<bool> UnconfirmedAsync() => Unconfirmed(await ReadAsync());
}

/// <summary>How a figure bounded to the declaration says it waits on one, in the same words everywhere.</summary>
public static class DeclarationWords
{
    public const string NotConfirmed = "not confirmed";
}
