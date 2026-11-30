using System.Net;
using Abom.WebAssembly.Services;
using Bunit;
using Microsoft.Extensions.DependencyInjection;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>The account, declaration and role reads are shared, and a failed one is never kept as an answer.</summary>
public sealed class SharedReadTests : AbomTestContext
{
    private const string Declared = """[{"owner":"acme","kind":"organization","enabled":true,"state":"confirmed"}]""";

    [Fact]
    public async Task ADeclarationThatCouldNotBeReadIsNotNothingDeclared()
    {
        var accounts = Services.GetRequiredService<AccountService>();
        Answer("api/owned-scope", Declared);
        Fail("api/owned-scope", HttpStatusCode.InternalServerError);

        await accounts.EnsureLoadedAsync();
        Assert.Null(accounts.Declared);

        Recover("api/owned-scope");
        await accounts.EnsureLoadedAsync();
        Assert.Equal("acme", Assert.Single(accounts.Declared!).Owner);
    }

    [Fact]
    public async Task WhoYouAreIsAskedAgainAfterAReadThatFailed()
    {
        var roles = Services.GetRequiredService<RoleService>();
        Answer("api/me", """{"mode":"local","user":null,"may":["abom/configure"]}""");
        Fail("api/me", HttpStatusCode.ServiceUnavailable);

        Assert.Null(await roles.MeAsync());

        Recover("api/me");
        Assert.Equal("local", (await roles.MeAsync())?.Mode);
    }

    [Fact]
    public async Task ADecisionThatCouldNotBeReadIsAskedAgain()
    {
        var declaration = Services.GetRequiredService<DeclarationService>();
        Answer("api/owned-scope/decision", """{"state":"signed","reason":""}""");
        Fail("api/owned-scope/decision", HttpStatusCode.InternalServerError);

        Assert.Null(await declaration.ReadAsync());

        Recover("api/owned-scope/decision");
        Assert.Equal("signed", (await declaration.ReadAsync())?.State);
    }

    // Shown as "nothing declared, so discovery will not start", a failed read would tell you to declare what you already have.
    [Fact]
    public void AccountsDoesNotSayNothingIsDeclaredWhenTheDeclarationCouldNotBeRead()
    {
        Answer("api/accounts", """{"authenticated":true,"login":"ada","host":"github.com","accounts":[]}""");
        Answer("api/owner-candidates", "[]");
        Fail("api/owned-scope", HttpStatusCode.InternalServerError);

        var cut = Render<Shared.SettingsAccounts>();

        cut.WaitForElement("[data-abom-declaration-unread]");
        Assert.DoesNotContain("Nothing is declared", cut.Markup);
    }
}
