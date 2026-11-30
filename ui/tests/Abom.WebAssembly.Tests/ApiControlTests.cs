using System.Net;
using Abom.WebAssembly.Models;
using Abom.WebAssembly.Services;
using Microsoft.Extensions.DependencyInjection;
using Xunit;

namespace Abom.WebAssembly.Tests;

public sealed class ApiControlTests
{
    [Theory]
    [InlineData("databases", "api/databases?scope=owned", "GET", false)]
    public async Task RefusableRequestsCarryTheirGuardWithoutLosingTransportErrors(
        string action, string path, string method, bool guarded)
    {
        using var handler = new Handler(request =>
        {
            Assert.Equal(guarded, request.Headers.Contains("X-Abom-Control"));
            Assert.Equal(method, request.Method.Method);
            throw new HttpRequestException("offline");
        });
        using var http = new HttpClient(handler) { BaseAddress = new Uri("http://localhost/") };
        var api = new AbomApi(http);
        var ct = TestContext.Current.CancellationToken;
        string? refusal = action switch
        {
            "databases" => (await api.GetDatabasesAsync("scope=owned", ct)).Refusal,
            _ => throw new InvalidOperationException(action),
        };
        Assert.Null(refusal);
        Assert.Equal($"{path}: offline", api.LastError);
    }

    private static HttpResponseMessage Response(HttpStatusCode status, string body) =>
        new(status) { Content = new StringContent(body, System.Text.Encoding.UTF8, "application/json") };

    private sealed class Handler(Func<HttpRequestMessage, Task<HttpResponseMessage>> send) : HttpMessageHandler
    {
        protected override Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request, CancellationToken cancellationToken) => send(request);
    }
}

/// <summary>Calls that answer with their refusal, sent through the handlers Program.cs puts in front of every request.</summary>
public sealed class RefusableControlTests : AbomTestContext
{
    // The handler marks the call as a control, so a cross-site form cannot send it, and the refusal comes back as one.
    [Theory]
    [InlineData("enumerate", "POST", "api/owned-scope/enumerate")]
    [InlineData("refresh", "POST", "api/accounts/refresh")]
    [InlineData("declare", "PUT", "api/owned-scope")]
    [InlineData("repositories", "POST", "api/accounts/acme/repositories")]
    [InlineData("properties", "POST", "api/accounts/acme/properties")]
    [InlineData("sign-out", "POST", "auth/logout")]
    [InlineData("start", "POST", "api/discovery/start")]
    [InlineData("pause", "POST", "api/discovery/pause")]
    [InlineData("resume", "POST", "api/discovery/resume-on-start")]
    [InlineData("suites", "PUT", "api/discovery/suites/owned")]
    [InlineData("requeue", "POST", "api/discovery/requeue/owned")]
    [InlineData("retry", "POST", "api/discovery/retry-unavailable")]
    [InlineData("resync", "POST", "api/discovery/resync")]
    [InlineData("prune", "POST", "api/prune/apply")]
    [InlineData("compact", "POST", "api/prune/compact")]
    [InlineData("test", "POST", "api/queries/test")]
    [InlineData("cancel", "POST", "api/runs/7/cancel")]
    [InlineData("scanning", "POST", "api/code-scanning/previews")]
    [InlineData("run", "POST", "api/runs?scope=owned")]
    [InlineData("execute", "POST", "api/runs/7/start")]
    [InlineData("advance", "POST", "api/queries/stage")]
    [InlineData("request", "POST", "api/query-requests")]
    [InlineData("edit-request", "PUT", "api/query-requests/7")]
    public async Task ARefusedControlIsMarkedAndItsRefusalIsNeverAnAnswer(string action, string method, string path)
    {
        RespondWrite(path, HttpStatusCode.Forbidden, """{"status":403,"code":"role-too-low","detail":"held"}""");
        var api = Services.GetRequiredService<AbomApi>();
        var ct = TestContext.Current.CancellationToken;

        (object? Answer, ApiProblem? Problem) outcome = action switch
        {
            "enumerate" => Outcome(await api.EnumerateOwnedScopeAsync(ct)),
            "refresh" => Outcome(await api.RefreshAccountsAsync(ct)),
            "declare" => Outcome(await api.SetOwnedScopeAsync([], ct)),
            "repositories" => Outcome(await api.ListAccountRepositoriesAsync("acme", ct)),
            "properties" => Outcome(await api.ReadAccountPropertiesAsync("acme", [], ct)),
            "sign-out" => Outcome(await api.SignOutAsync(ct)),
            "start" => Outcome(await api.SetDiscoveryAsync(true, ct)),
            "pause" => Outcome(await api.SetDiscoveryAsync(false, ct)),
            "resume" => Outcome(await api.SetResumeOnStartAsync(true, ct)),
            "suites" => Outcome(await api.SetTierSuitesAsync("owned", ["suite"], ct)),
            "requeue" => Outcome(await api.RequeueTierAsync("owned", ct)),
            "retry" => Outcome(await api.RetryUnavailableAsync(ct)),
            "resync" => Outcome(await api.ResyncAsync([], ["acme"], ct)),
            "prune" => Outcome(await api.ApplyPruneAsync("P1", false, ct)),
            "compact" => Outcome(await api.CompactPruneAsync(ct)),
            "test" => Outcome(await api.TestQueryAsync("acme/test", "v1", ct)),
            "cancel" => Outcome(await api.CancelAnalysisRunAsync(7, ct)),
            "scanning" => Outcome(await api.SendCodeScanningAsync<SetupPreview>("api/code-scanning/previews", null, ct)),
            "run" => Outcome(await api.StartAnalysisRunAsync("scope=owned", [], false, ct)),
            "execute" => Outcome(await api.ExecuteAnalysisRunAsync(7, ct)),
            "advance" => Outcome(await api.AdvanceQueryStageAsync("acme/test", "v1", "test", ct)),
            "request" => Outcome(await api.SaveQueryRequestAsync(new QueryRequest(), ct)),
            "edit-request" => Outcome(await api.SaveQueryRequestAsync(new QueryRequest { RowId = 7 }, ct)),
            _ => throw new InvalidOperationException(action),
        };

        var sent = Assert.Single(Sent);
        Assert.Equal((method, true), (sent.Method, sent.Control));
        Assert.EndsWith(path, sent.Url);
        Assert.Null(outcome.Answer);
        Assert.Equal(("role-too-low", "held", 403), (outcome.Problem?.Code, outcome.Problem?.Detail, outcome.Problem?.Status));
    }

    // A body that is not the server's problem still says the call was refused, and with what status.
    [Fact]
    public async Task ARefusalWithoutAProblemBodyStillCarriesItsStatus()
    {
        RespondWrite("api/owned-scope/enumerate", HttpStatusCode.Conflict, "{}");

        var (answer, problem) = await Services.GetRequiredService<AbomApi>().EnumerateOwnedScopeAsync(TestContext.Current.CancellationToken);

        Assert.Null(answer);
        Assert.Equal(409, problem?.Status);
        Assert.Contains("409", problem?.Detail);
    }

    private static (object? Answer, ApiProblem? Problem) Outcome<T>(ApiResult<T> result) => (result.Answer, result.Problem);
}
