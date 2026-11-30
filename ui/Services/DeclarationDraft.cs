using System.Text.Json;
using Abom.WebAssembly.Models;

namespace Abom.WebAssembly.Services;

/// <summary>The declaration being edited, held apart from the page as RunDraft holds a run, so another tab does not lose it.</summary>
public sealed class DeclarationDraft(AbomApi api, AccountService accounts, TutorialService tutorial)
{
    private readonly List<DraftAccount> _accounts = [];
    private bool _seeded;
    private IDisposable? _blocking;

    public IReadOnlyList<DraftAccount> Accounts => _accounts;

    /// <summary>What the draft would admit and drop, or null when it is not dirty or could not be asked.</summary>
    public ScopePreview? Preview { get; private set; }

    public event Action? Changed;

    /// <summary>Whether the draft differs from the declaration on record.</summary>
    public bool Dirty => _seeded && Canonical(ToAccounts()) != Canonical(accounts.Declared ?? []);

    /// <summary>Starts from the declaration on record, unless an edit not yet saved is under way.</summary>
    public void EnsureSeeded()
    {
        if (!Dirty) Seed();
    }

    public void Seed()
    {
        _accounts.Clear();
        _accounts.AddRange((accounts.Declared ?? []).Select(DraftAccount.From));
        _seeded = accounts.Declared is not null;
        Preview = null;
        Protect();
        Changed?.Invoke();
    }

    public bool Has(string owner) =>
        _accounts.Any(d => string.Equals(d.Owner, owner, StringComparison.OrdinalIgnoreCase));

    public DraftAccount Add(string owner, string kind, bool includesOnly = false)
    {
        var account = new DraftAccount { Owner = owner.Trim(), Kind = kind, IncludesOnly = includesOnly, IsNew = true };
        _accounts.Add(account);
        return account;
    }

    public void Remove(DraftAccount account)
    {
        _accounts.Remove(account);
        _choosing.Remove(account.Owner);
        _editing.Remove(account.Owner);
    }

    /// <summary>Says an edit happened: a tutorial waits for it, and what it would change is asked again.</summary>
    public async Task EditedAsync()
    {
        Protect();
        Changed?.Invoke();
        // A preview that cannot be read says nothing, rather than holding the edit back.
        Preview = Dirty ? (await api.PreviewOwnedScopeAsync(ToAccounts())).Answer : null;
        Changed?.Invoke();
    }

    public IReadOnlyList<DeclaredAccount> ToAccounts() => [.. _accounts.Select(d => d.ToAccount())];

    private readonly HashSet<string> _choosing = new(StringComparer.OrdinalIgnoreCase);
    private readonly HashSet<string> _editing = new(StringComparer.OrdinalIgnoreCase);
    private readonly Dictionary<string, AccountRepositories> _listed = new(StringComparer.OrdinalIgnoreCase);
    private readonly Dictionary<string, PropertyRead> _properties = new(StringComparer.OrdinalIgnoreCase);

    /// <summary>Whose repositories are offered to choose from.</summary>
    public bool Choosing(string owner) => _choosing.Contains(owner);

    public void Choose(string owner, bool open)
    {
        if (open) _choosing.Add(owner);
        else _choosing.Remove(owner);
        Changed?.Invoke();
    }

    /// <summary>Whose custom properties are offered to scope by.</summary>
    public bool Editing(string owner) => _editing.Contains(owner);

    public void Edit(string owner, bool open)
    {
        if (open) _editing.Add(owner);
        else _editing.Remove(owner);
        Changed?.Invoke();
    }

    /// <summary>An account's repositories as GitHub listed them this visit; a listing that failed is not kept.</summary>
    public AccountRepositories? Listed(string owner) => _listed.GetValueOrDefault(owner);

    public void Keep(AccountRepositories listed)
    {
        if (listed.Problem is null) _listed[listed.Owner] = listed;
        Changed?.Invoke();
    }

    /// <summary>What GitHub last said an organization defines and carries, kept after its editor closes.</summary>
    public PropertyRead? Properties(string owner) => _properties.GetValueOrDefault(owner);

    public PropertyRead ReadingProperties(string owner)
    {
        var read = _properties.GetValueOrDefault(owner) ?? new PropertyRead();
        _properties[owner] = read;
        return read;
    }

    public void Read() => Changed?.Invoke();

    private void Protect()
    {
        if (Dirty)
        {
            _blocking ??= tutorial.BlockStart("Save or discard the ownership edit before starting a tutorial.");
            return;
        }
        _blocking?.Dispose();
        _blocking = null;
    }

    private static string Canonical(IEnumerable<DeclaredAccount> declared) =>
        string.Join(";", declared
            .OrderBy(a => a.Owner, StringComparer.OrdinalIgnoreCase)
            .Select(a => string.Join("|",
                a.Owner.ToLowerInvariant(), a.Kind, a.Enabled, a.IncludesOnly,
                string.Join(",", a.Includes.OrderBy(i => i, StringComparer.OrdinalIgnoreCase)),
                string.Join("+", a.Properties.Select(c => ClauseKey(c.Terms)).Order(StringComparer.Ordinal)))));

    /// <summary>A scope's identity; a value may hold any character, so it is keyed by its JSON rather than a delimiter.</summary>
    public static string ClauseKey(IEnumerable<PropertyTerm> terms) =>
        JsonSerializer.Serialize(terms
            .Select(t => new[] { t.Name.ToLowerInvariant(), t.Value })
            .OrderBy(t => t[0], StringComparer.Ordinal).ThenBy(t => t[1], StringComparer.Ordinal));

    /// <summary>One organization's custom properties as GitHub answered them, and how many repositories carry each scope.</summary>
    public sealed class PropertyRead
    {
        public bool Loading { get; set; }
        public AccountProperties? Answer { get; set; }
        public ApiProblem? Problem { get; set; }

        /// <summary>How many repositories carry each scope now, by <see cref="ClauseKey"/>.</summary>
        public Dictionary<string, int> Counts { get; } = new(StringComparer.Ordinal);
    }
}

/// <summary>One account of the declaration as it is being edited, written whole as SetOwnedScope replaces whole.</summary>
public sealed class DraftAccount
{
    public string Owner { get; init; } = string.Empty;
    public string Kind { get; init; } = "organization";
    public bool Enabled { get; set; } = true;
    public bool IncludesOnly { get; set; }

    /// <summary>The repositories named, in the order chosen, kept even when GitHub does not list one.</summary>
    public List<string> Chosen { get; set; } = [];

    /// <summary>What gh said about the stored row; a row not yet written has none.</summary>
    public string State { get; init; } = string.Empty;

    public string DeclaredBy { get; init; } = string.Empty;

    /// <summary>Added while editing and not yet written.</summary>
    public bool IsNew { get; init; }

    /// <summary>Property scopes, each the terms a repository must all carry, added or removed whole.</summary>
    public List<List<PropertyTerm>> Clauses { get; set; } = [];

    public bool Contradicted => State == "contradicted";

    // A row about to be saved is about to be accounted for.
    public bool Unaccounted => !IsNew && string.IsNullOrEmpty(DeclaredBy);

    public bool NamesNothing => Names().Length == 0 && Clauses.Count == 0;

    public bool Has(string repo) => Chosen.Contains(repo, StringComparer.OrdinalIgnoreCase);

    public string[] Names() => Chosen
        .Select(n => n.Trim()).Where(n => n.Length > 0)
        .Distinct(StringComparer.OrdinalIgnoreCase).ToArray();

    public static DraftAccount From(DeclaredAccount a) => new()
    {
        Owner = a.Owner,
        Kind = a.Kind,
        Enabled = a.Enabled,
        IncludesOnly = a.IncludesOnly,
        Chosen = [.. a.Includes],
        Clauses = a.Properties.Select(c => c.Terms.ToList()).ToList(),
        State = a.State,
        DeclaredBy = a.DeclaredBy,
    };

    // IncludesOnly travels as set: derived from Names() being empty, clearing the last include would widen the account to everything.
    public DeclaredAccount ToAccount() => new()
    {
        Owner = Owner,
        Kind = Kind,
        Enabled = Enabled,
        IncludesOnly = IncludesOnly,
        Includes = Names(),
        Properties = Clauses.Select(c => new PropertyClause { Terms = [.. c] }).ToList(),
    };
}
