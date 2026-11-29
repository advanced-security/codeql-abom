using System.Net;
using System.Reflection;
using System.Text.Json;
using Abom.WebAssembly.Models;
using Abom.WebAssembly.Services;
using Microsoft.Extensions.DependencyInjection;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>Every AbomApi call, found by reflection and sent through Program.cs's handlers, goes through one pipeline.</summary>
public sealed class ApiControlTests : AbomTestContext
{
    private AbomApi Api => Services.GetRequiredService<AbomApi>();

    private static IEnumerable<MethodInfo> Calls => ApiCalls.All;

    private static Task<object?> Call(AbomApi api, MethodInfo method) => ApiCalls.Call(api, method);

    private static (object? Answer, ApiProblem? Problem) Outcome(object? result) =>
        result?.GetType() is { IsGenericType: true } t && t.GetGenericTypeDefinition() == typeof(ApiResult<>)
            ? (t.GetProperty(nameof(ApiResult<object>.Answer))!.GetValue(result),
               (ApiProblem?)t.GetProperty(nameof(ApiResult<object>.Problem))!.GetValue(result))
            : (result, null);

    private static bool IsResult(MethodInfo m) =>
        m.ReturnType.GetGenericArguments() is [{ IsGenericType: true } r] && r.GetGenericTypeDefinition() == typeof(ApiResult<>);

    // The header is what keeps a cross-site form from controlling ABOM; a read carrying it would hide a write that lacks it.
    [Fact]
    public async Task EveryCallThatChangesSomethingCarriesTheControlHeaderAndNoReadDoes()
    {
        foreach (var method in Calls)
        {
            await Call(Api, method);
        }

        Assert.Contains(Sent, r => r.Method == "PUT");
        Assert.Contains(Sent, r => r.Method == "DELETE");
        Assert.All(Sent, r => Assert.True(r.Control == (r.Method != "GET"), $"{r.Method} {r.Url}"));
    }

    // The server attributes every action to the identity it verified, so nothing the interface sends names one.
    [Fact]
    public async Task NoCallNamesWhoIsActing()
    {
        foreach (var method in Calls)
        {
            await Call(Api, method);
        }

        Assert.All(Sent.Where(r => r.Body.Length > 0), r =>
        {
            using var body = JsonDocument.Parse(r.Body);
            if (body.RootElement.ValueKind != JsonValueKind.Object) return;
            Assert.DoesNotContain(body.RootElement.EnumerateObject(), p => p.Name is "by" or "grantedBy"
                || p.Name == "requestedBy" && p.Value.GetString() is { Length: > 0 });
        });
    }

    [Fact]
    public async Task ARefusalNeverBecomesAnAnswer()
    {
        Refuse("api/", HttpStatusCode.Forbidden, "held");
        Refuse("auth/", HttpStatusCode.Forbidden, "held");

        foreach (var method in Calls.Where(m => m.Name != nameof(AbomApi.GetFindingsSuggestionAsync)))
        {
            var (answer, problem) = Outcome(await Call(Api, method));
            Assert.True(answer is null, $"{method.Name} answered a refusal");
            if (IsResult(method))
            {
                Assert.Equal(("refused", "held", 403), (problem?.Code, problem?.Detail, problem?.Status));
            }
            Assert.EndsWith(": held", Api.LastError);
        }
    }

    [Fact]
    public async Task AnUnansweredCallSaysABOMCouldNotBeReachedAndKeepsTheAddress()
    {
        TimeOut("api/");
        TimeOut("auth/");

        foreach (var method in Calls.Where(m => m.Name != nameof(AbomApi.GetFindingsSuggestionAsync)))
        {
            var (answer, problem) = Outcome(await Call(Api, method));
            Assert.Null(answer);
            if (IsResult(method))
            {
                Assert.Equal((ApiProblem.UnreachableCode, "ABOM could not be reached"), (problem?.Code, problem?.Title));
            }
            Assert.Equal(Sent[^1].Url.Replace("http://localhost/", ""), Api.LastError?.Split(": ")[0]);
        }
    }

    // A refusal whose body is not the server's problem still says it was refused, and with what status.
    [Fact]
    public async Task ARefusalWithoutAProblemBodyStillCarriesItsStatus()
    {
        RespondWrite("api/queries/test", HttpStatusCode.Conflict, "{\"status\":409,\"code\":\"conflict\",\"detail\":null}");

        var (answer, problem) = await Api.TestQueryAsync("acme/test", "v1", TestContext.Current.CancellationToken);

        Assert.Null(answer);
        Assert.Equal(409, problem?.Status);
        Assert.Contains("409", problem?.Detail);
    }

    [Theory]
    [InlineData("test", "POST", "api/queries/test", """{"queryId":"acme/test","queryVersion":"v1"}""")]
    [InlineData("cancel", "POST", "api/runs/7/cancel", "")]
    [InlineData("pool", "PUT", "api/pools", """{"pool":"git","unit":"requests","perHour":42,"burst":2}""")]
    [InlineData("scanning", "POST", "api/code-scanning/previews", "{}")]
    [InlineData("edit-request", "PUT", "api/query-requests/7", null)]
    [InlineData("forget", "DELETE", "api/views/mine", "")]
    public async Task AControlKeepsItsMethodPathAndBody(string action, string method, string path, string? body)
    {
        var ct = TestContext.Current.CancellationToken;
        object? answered = action switch
        {
            "test" => await Api.TestQueryAsync("acme/test", "v1", ct),
            "cancel" => await Api.CancelAnalysisRunAsync(7, ct),
            "pool" => await Api.SetPoolRateAsync("git", "requests", 42, 2, ct),
            "scanning" => await Api.SendCodeScanningAsync<SetupPreview>("api/code-scanning/previews", null, ct),
            "edit-request" => await Api.SaveQueryRequestAsync(new QueryRequest { RowId = 7 }, ct),
            "forget" => await Api.ForgetViewAsync("mine", ct),
            _ => throw new InvalidOperationException(action),
        };

        Assert.NotNull(answered);
        var sent = Assert.Single(Sent);
        Assert.Equal((method, "http://localhost/" + path, true), (sent.Method, sent.Url, sent.Control));
        if (body is not null) Assert.Equal(body, sent.Body);
    }
}

/// <summary>Every public call AbomApi makes, invoked with stand-in arguments, so a call added later is covered without being listed.</summary>
internal static class ApiCalls
{
    public static IEnumerable<MethodInfo> All => typeof(AbomApi)
        .GetMethods(BindingFlags.Public | BindingFlags.Instance | BindingFlags.DeclaredOnly)
        .Where(m => typeof(Task).IsAssignableFrom(m.ReturnType));

    public static async Task<object?> Call(AbomApi api, MethodInfo method)
    {
        var call = method.IsGenericMethodDefinition ? method.MakeGenericMethod(typeof(object)) : method;
        var task = (Task)call.Invoke(api, [.. call.GetParameters().Select(p => StandIn(p.ParameterType))])!;
        await task;
        return task.GetType().GetProperty(nameof(Task<int>.Result))?.GetValue(task);
    }

    private static object? StandIn(Type type) => type switch
    {
        _ when type == typeof(string) => "api/x",
        _ when type == typeof(int) => 7,
        _ when type == typeof(long) => 7L,
        _ when type == typeof(bool) => false,
        _ when type == typeof(object) => new { },
        _ when type == typeof(CancellationToken) => TestContext.Current.CancellationToken,
        _ when Nullable.GetUnderlyingType(type) is { } inner => StandIn(inner),
        _ when type.IsGenericType && type.GetGenericTypeDefinition() is var shape
            && (shape == typeof(IReadOnlyList<>) || shape == typeof(IEnumerable<>)) =>
            Array.CreateInstance(type.GetGenericArguments()[0], 0),
        _ => Activator.CreateInstance(type),
    };
}
