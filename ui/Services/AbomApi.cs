using System.Diagnostics;
using System.Net;
using System.Net.Http.Json;
using System.Text.Json;
using Abom.WebAssembly.Models;

namespace Abom.WebAssembly.Services;

/// <summary>
/// The API through one <see cref="SendAsync{T}"/>: a read answers null when unread, a control an <see cref="ApiResult{T}"/>; nothing is cached, since discovery changes the store.
/// </summary>
public sealed class AbomApi(HttpClient http, TutorialService? tutorial = null)
{
    private static readonly JsonSerializerOptions Json = new()
    {
        PropertyNameCaseInsensitive = true,
    };

    public Task<Summary?> GetSummaryAsync(CancellationToken ct = default) => ReadAsync<Summary>("api/summary", ct);

    public Task<AccountIdentity?> GetAccountsAsync(CancellationToken ct = default) =>
        ReadAsync<AccountIdentity>("api/accounts", ct);

    /// <summary>Re-asks gh who you are; a POST because it runs a subprocess.</summary>
    public Task<ApiResult<AccountIdentity>> RefreshAccountsAsync(CancellationToken ct = default) =>
        SendAsync<AccountIdentity>(HttpMethod.Post, "api/accounts/refresh", null, ct);

    /// <summary>Which repositories an account holds, asked of GitHub with your gh token; guarded, because it names private repositories.</summary>
    public Task<ApiResult<AccountRepositories>> ListAccountRepositoriesAsync(string owner, CancellationToken ct = default) =>
        SendAsync<AccountRepositories>(HttpMethod.Post, $"api/accounts/{Uri.EscapeDataString(owner)}/repositories", null, ct);

    /// <summary>An organization's custom properties, with how many repositories carry each of <paramref name="clauses"/> now.</summary>
    public Task<ApiResult<AccountProperties>> ReadAccountPropertiesAsync(
        string owner, IReadOnlyList<IReadOnlyList<PropertyTerm>> clauses, CancellationToken ct = default) =>
        SendAsync<AccountProperties>(HttpMethod.Post, $"api/accounts/{Uri.EscapeDataString(owner)}/properties", new { clauses }, ct);

    public async Task<IReadOnlyList<OwnerCandidate>?> GetOwnerCandidatesAsync(CancellationToken ct = default) =>
        await ReadAsync<List<OwnerCandidate>>("api/owner-candidates", ct);

    public Task<InstanceInfo?> GetInstanceAsync(CancellationToken ct = default) => ReadAsync<InstanceInfo>("api/instance", ct);

    public Task<DiscoveryState?> GetDiscoveryAsync(CancellationToken ct = default) =>
        ReadAsync<DiscoveryState>("api/discovery/status", ct);

    public Task<Objective?> GetObjectiveAsync(CancellationToken ct = default) =>
        ReadAsync<Objective>("api/discovery/objective", ct);

    /// <summary>Starts or pauses discovery, which clones repositories and runs CodeQL.</summary>
    public Task<ApiResult<DiscoveryState>> SetDiscoveryAsync(bool running, CancellationToken ct = default) =>
        SendAsync<DiscoveryState>(HttpMethod.Post, running ? "api/discovery/start" : "api/discovery/pause", null, ct);

    /// <summary>Records whether a server start may resume a crawl that was running.</summary>
    public Task<ApiResult<DiscoveryState>> SetResumeOnStartAsync(bool resume, CancellationToken ct = default) =>
        SendAsync<DiscoveryState>(HttpMethod.Post, "api/discovery/resume-on-start", new { resume }, ct);

    /// <summary>Runs a version's tests; <c>codeql test run</c> forms the verdict against the checked-in <c>.expected</c>.</summary>
    public Task<ApiResult<QueryCatalog>> TestQueryAsync(string queryId, string version, CancellationToken ct = default) =>
        SendAsync<QueryCatalog>(HttpMethod.Post, "api/queries/test", new { queryId, queryVersion = version }, ct);

    /// <summary>Stops a run under way, keeping what it has already analyzed.</summary>
    public Task<ApiResult<AnalysisRun>> CancelAnalysisRunAsync(long id, CancellationToken ct = default) =>
        SendAsync<AnalysisRun>(HttpMethod.Post, $"api/runs/{id}/cancel", null, ct);

    public Task<SuiteBinding?> GetTierSuitesAsync(CancellationToken ct = default) =>
        ReadAsync<SuiteBinding>("api/discovery/suites", ct);

    /// <summary>Rewrites what one tier runs, from the next round, because a round resolves its queries once.</summary>
    public Task<ApiResult<SuiteBinding>> SetTierSuitesAsync(string tier, IReadOnlyList<string> suites, CancellationToken ct = default) =>
        SendAsync<SuiteBinding>(HttpMethod.Put, $"api/discovery/suites/{Uri.EscapeDataString(tier)}", suites, ct);

    public Task<CodeScanningReadings?> GetCodeScanningReadingsAsync(CancellationToken ct = default) =>
        ReadAsync<CodeScanningReadings>("api/code-scanning/readings?summary=true", ct);

    public Task<CodeScanningWriteMode?> GetCodeScanningWriteModeAsync(CancellationToken ct = default) =>
        ReadAsync<CodeScanningWriteMode>("api/code-scanning/writes", ct);

    public async Task<IReadOnlyList<SetupBatch>?> GetSetupBatchesAsync(CancellationToken ct = default) =>
        await ReadAsync<List<SetupBatch>>("api/code-scanning/batches", ct);

    public Task<SetupLedgerPage?> GetSetupLedgerAsync(int top, CancellationToken ct = default) =>
        ReadAsync<SetupLedgerPage>($"api/code-scanning/ledger?top={top}", ct);

    /// <summary>One write to the default setup endpoints: a preview, an approval, a batch or an action on one.</summary>
    public Task<ApiResult<T>> SendCodeScanningAsync<T>(string path, object? body, CancellationToken ct = default) =>
        SendAsync<T>(HttpMethod.Post, path, body ?? new { }, ct);

    public Task<PoolsReport?> GetPoolsAsync(CancellationToken ct = default) => ReadAsync<PoolsReport>("api/pools", ct);

    /// <summary>Sets one pool's rate, or clears it with a null rate.</summary>
    public Task<ApiResult<PoolsReport>> SetPoolRateAsync(string pool, string unit, int? perHour, int burst, CancellationToken ct = default) =>
        SendAsync<PoolsReport>(HttpMethod.Put, "api/pools", new { pool, unit, perHour, burst }, ct);

    /// <summary>Puts a whole tier back in the queue, so a changed suite runs over work already analyzed.</summary>
    public Task<ApiResult<DiscoveryState>> RequeueTierAsync(string tier, CancellationToken ct = default) =>
        SendAsync<DiscoveryState>(HttpMethod.Post, $"api/discovery/requeue/{Uri.EscapeDataString(tier)}", null, ct);

    /// <summary>Puts back only what the bound suites, as CodeQL resolves them now, have not analyzed.</summary>
    public Task<ApiResult<RequeueResult>> RequeueStaleAsync(CancellationToken ct = default) =>
        SendAsync<RequeueResult>(HttpMethod.Post, "api/discovery/requeue-stale", null, ct);

    /// <summary>Puts back the dependencies one repository names, ahead of the ranking.</summary>
    public Task<ApiResult<RequeueResult>> RequeueRepositoryAsync(string repository, CancellationToken ct = default) =>
        SendAsync<RequeueResult>(HttpMethod.Post, "api/discovery/requeue-repository", new { repository }, ct);

    /// <summary>Puts back exactly the Coverage rows and accounts chosen, ahead of the ranking.</summary>
    public Task<ApiResult<ResyncResult>> ResyncAsync(
        IEnumerable<FrontierItem> rows, IEnumerable<string> accounts, CancellationToken ct = default) =>
        SendAsync<ResyncResult>(HttpMethod.Post, "api/discovery/resync",
            new { rows = rows.Select(r => new { nodeKey = r.NodeKey, @ref = r.Ref }), accounts }, ct);

    /// <summary>Puts back every dependency that could not be fetched; only you know that access changed.</summary>
    public Task<ApiResult<RequeueResult>> RetryUnavailableAsync(CancellationToken ct = default) =>
        SendAsync<RequeueResult>(HttpMethod.Post, "api/discovery/retry-unavailable", null, ct);

    /// <summary>Runs GitHub's no-fix lock verification of one repository's current commit.</summary>
    public Task<ApiResult<LockVerification>> VerifyLockAsync(string repository, string mode, CancellationToken ct = default) =>
        SendAsync<LockVerification>(HttpMethod.Post, "api/locks/verify", new { repository, mode }, ct);

    public Task<GraphVersion?> GetGraphVersionAsync(CancellationToken ct = default) =>
        ReadAsync<GraphVersion>("api/graph/version", ct);

    /// <summary>What leaving the declared closure would remove. Changes nothing.</summary>
    public Task<PruneView?> GetPruneAsync(CancellationToken ct = default) => ReadAsync<PruneView>("api/prune", ct);

    /// <summary>Removes what the preview <paramref name="proof"/> showed, or refuses with the removal as it now stands in <see cref="ApiProblem.View"/>.</summary>
    public Task<ApiResult<PruneView>> ApplyPruneAsync(string proof, bool majority, CancellationToken ct = default) =>
        SendAsync<PruneView>(HttpMethod.Post, "api/prune/apply", new { proof, majority }, ct);

    /// <summary>Deletes what is already removed from view. Not reversible: only re-analysis rebuilds it.</summary>
    public Task<ApiResult<PruneView>> CompactPruneAsync(CancellationToken ct = default) =>
        SendAsync<PruneView>(HttpMethod.Post, "api/prune/compact", null, ct);

    public async Task<IReadOnlyList<RemediationItem>?> GetRemediationAsync(int top = 50, CancellationToken ct = default) =>
        (await GetPageAsync<AdvisoriesPage>("api/remediation", "", top, 0, null, false, ct)).Answer?.Items;

    /// <summary>What you can narrow by, answered from the language rather than the corpus, so it holds before a crawl.</summary>
    public async Task<IReadOnlyList<FilterTerm>?> GetFilterTermsAsync(CancellationToken ct = default) =>
        await ReadAsync<List<FilterTerm>>("api/filters", ct);

    /// <summary>How many values each term has; a term missing from the answer is one nobody counted.</summary>
    public async Task<IReadOnlyDictionary<string, int>?> GetFilterValueCountsAsync(CancellationToken ct = default) =>
        await ReadAsync<Dictionary<string, int>>("api/filters/counts", ct);

    /// <summary>The built-in named views merged with the ones you saved.</summary>
    public async Task<IReadOnlyList<NamedView>?> GetViewsAsync(CancellationToken ct = default) =>
        await ReadAsync<List<NamedView>>("api/views", ct);

    public Task<QueryCatalog?> GetQueryCatalogAsync(CancellationToken ct = default) => ReadAsync<QueryCatalog>("api/queries", ct);

    /// <summary>Asks for a run over what <paramref name="predicate"/> resolves to, sent in the query string so the server parses it as the graph does.</summary>
    public async Task<ApiResult<AnalysisRun>> StartAnalysisRunAsync(
        string predicate, IReadOnlyList<AnalysisQueryRef> queries, bool held, CancellationToken ct = default) =>
        WatchRun(await SendAsync<AnalysisRun>(HttpMethod.Post, "api/runs?" + predicate, new { queries, held }, ct));

    private ApiResult<AnalysisRun> WatchRun(ApiResult<AnalysisRun> result)
    {
        if (result.Answer is { State: "pending" or "running" } run)
        {
            tutorial?.WatchWork($"run:{run.RowId}", "Finish or cancel the run on CodeQL / Runs before starting a tutorial.",
                async token => (await GetAnalysisRunAsync(run.RowId, token)) is { } current
                    ? current.State is "pending" or "running" : null);
        }
        return result;
    }

    public async Task<IReadOnlyList<AnalysisRun>?> GetAnalysisRunsAsync(CancellationToken ct = default) =>
        (await ReadAsync<AnalysisRunList>("api/runs", ct))?.Runs;

    /// <summary>
    /// What a run over <paramref name="predicate"/> would cover, before anything runs. The server's
    /// refusal comes back verbatim, since it names the term a run cannot apply.
    /// </summary>
    public Task<(DatabaseSet? Set, string? Refusal)> GetDatabasesAsync(
        string predicate, CancellationToken ct = default)
    {
        var url = "api/databases?" + predicate;
        return ReadRefusableAsync<DatabaseSet>(url, () => http.GetAsync(url, ct), "this scope", ct);
    }

    public Task<QueryRequestList?> GetQueryRequestsAsync(CancellationToken ct = default) =>
        ReadAsync<QueryRequestList>("api/query-requests", ct);

    public Task<ApiResult<QueryRequestList>> SaveQueryRequestAsync(QueryRequest request, CancellationToken ct = default) =>
        request.RowId == 0
            ? SendAsync<QueryRequestList>(HttpMethod.Post, "api/query-requests", request, ct)
            : SendAsync<QueryRequestList>(HttpMethod.Put, $"api/query-requests/{request.RowId}", request, ct);

    /// <summary>Deletes a request with its sessions and their timelines; files a session wrote stay in the pack.</summary>
    public Task<ApiResult<QueryRequestList>> DeleteQueryRequestAsync(long request, CancellationToken ct = default) =>
        SendAsync<QueryRequestList>(HttpMethod.Delete, $"api/query-requests/{request}", null, ct);

    /// <summary>Whether an agent session could start and, for each thing it needs, why not; fresh probes each CLI again.</summary>
    public Task<AuthoringReadiness?> GetAuthoringReadinessAsync(bool fresh = false, CancellationToken ct = default) =>
        ReadAsync<AuthoringReadiness>(fresh ? "api/authoring/readiness?fresh=1" : "api/authoring/readiness", ct);

    /// <summary>
    /// Names the executable a tool runs, checked by the server first; empty returns it to the
    /// flag or environment default.
    /// </summary>
    public Task<(AuthoringReadiness? Readiness, string? Refusal)> SetToolPathAsync(
        string tool, string path, string by, CancellationToken ct = default) =>
        ControlAsync<AuthoringReadiness>(HttpMethod.Put, $"api/authoring/tools/{Uri.EscapeDataString(tool)}",
            new { path, by }, ct);

    /// <summary>What a linked example reads as, read by the server from GitHub without keeping anything.</summary>
    public Task<ApiResult<RequestExample>> ReadRequestExampleAsync(RequestExample example, CancellationToken ct = default) =>
        SendAsync<RequestExample>(HttpMethod.Post, "api/query-requests/example", example, ct);

    public Task<AnalysisRun?> GetAnalysisRunAsync(long id, CancellationToken ct = default) =>
        ReadAsync<AnalysisRun>($"api/runs/{id}", ct);

    public Task<AuthoringSessionList?> GetAuthoringSessionsAsync(long request, CancellationToken ct = default) =>
        ReadAsync<AuthoringSessionList>($"api/query-requests/{request}/sessions", ct);

    public async Task<ApiResult<AuthoringSession>> StartAuthoringSessionAsync(long request, CancellationToken ct = default)
    {
        var result = await SendAsync<AuthoringSession>(HttpMethod.Post, $"api/query-requests/{request}/sessions", new { }, ct);
        if (result.Answer is { State: "running" } session)
        {
            tutorial?.WatchWork($"session:{session.RowId}", "Finish or stop the authoring session on CodeQL / Requests before starting a tutorial.",
                async token => (await GetAuthoringSessionsAsync(request, token))?.Sessions
                    .FirstOrDefault(s => s.RowId == session.RowId) is { } current ? current.State == "running" : null);
        }
        return result;
    }

    public Task<ApiResult<AuthoringSessionList>> StopAuthoringSessionAsync(long request, CancellationToken ct = default) =>
        SendAsync<AuthoringSessionList>(HttpMethod.Post, $"api/query-requests/{request}/sessions/stop", null, ct);

    /// <summary>One page of the audit log; a 400 or 404 refuses the filters, which is not an empty log.</summary>
    public Task<ApiResult<AuthoringEventPage>> GetAuditEventsAsync(string query, CancellationToken ct = default) =>
        SendAsync<AuthoringEventPage>(HttpMethod.Get, "api/authoring-events" + (query.Length > 0 ? "?" + query : ""), null, ct);

    public Task<ApiResult<AuditSession>> GetAuditSessionAsync(long session, CancellationToken ct = default) =>
        SendAsync<AuditSession>(HttpMethod.Get, $"api/authoring-sessions/{session}", null, ct);

    public Task<AuditSessionList?> GetAuditSessionsAsync(string query, CancellationToken ct = default) =>
        ReadAsync<AuditSessionList>($"api/authoring-sessions?{query}", ct);

    /// <summary>The trees a request's sessions printed, without their bodies.</summary>
    public async Task<IReadOnlyList<AuthoringAst>> GetAuthoringAstsAsync(long request, CancellationToken ct = default) =>
        (await ReadAsync<AuthoringAstList>($"api/query-requests/{request}/asts", ct))?.Asts ?? [];

    public Task<AuthoringAst?> GetAuthoringAstAsync(long id, CancellationToken ct = default) =>
        ReadAsync<AuthoringAst>($"api/authoring-asts/{id}", ct);

    /// <summary>The trees printed for a query, by a session or by ABOM, without their bodies.</summary>
    public async Task<IReadOnlyList<AuthoringAst>?> GetQueryAstsAsync(string queryId, CancellationToken ct = default) =>
        (await ReadAsync<AuthoringAstList>($"api/queries/asts?query={Uri.EscapeDataString(queryId)}", ct))?.Asts;

    /// <summary>The files a step of a query on disk was read from, as they are now.</summary>
    public Task<StepShown?> GetQueryStepAsync(string queryId, string step, CancellationToken ct = default) =>
        ReadAsync<StepShown>($"api/queries/step?query={Uri.EscapeDataString(queryId)}&step={Uri.EscapeDataString(step)}", ct);

    /// <summary>Has ABOM print a query's tree over its test database.</summary>
    public Task<ApiResult<QueryCatalog>> PrintQueryAstAsync(string queryId, string queryVersion, CancellationToken ct = default) =>
        SendAsync<QueryCatalog>(HttpMethod.Post, "api/queries/ast", new { queryId, queryVersion }, ct);

    public Task<DraftSessionList?> GetDraftsAsync(long run, CancellationToken ct = default) =>
        ReadAsync<DraftSessionList>($"api/runs/{run}/drafts", ct);

    /// <summary>Starts an agent drafting a request from what was picked; nothing is filed by it.</summary>
    public async Task<(AuthoringSession? Session, string? Refusal)> StartDraftAsync(
        long run, string queryId, IReadOnlyList<RequestEvidence> evidence, string by, CancellationToken ct = default)
    {
        var result = await ControlAsync<AuthoringSession>($"api/runs/{run}/drafts", new { queryId, by, evidence }, ct);
        if (result.Answer is { State: "running" } session)
            tutorial?.WatchWork($"session:{session.RowId}", "Finish or stop the request draft before starting a tutorial.",
                async token => (await GetDraftsAsync(run, token))?.Drafts
                    .FirstOrDefault(s => s.RowId == session.RowId) is { } current ? current.State == "running" : null);
        return result;
    }

    /// <summary>Stops the session drafting from a run.</summary>
    public Task<(DraftSessionList? List, string? Refusal)> StopDraftAsync(long run, CancellationToken ct = default) =>
        ControlAsync<DraftSessionList>($"api/runs/{run}/drafts/stop", null, ct);

    /// <summary>A guarded POST whose refusal is the reader's to read.</summary>
    private Task<(T? Answer, string? Refusal)> ControlAsync<T>(string path, object? body, CancellationToken ct) =>
        ControlAsync<T>(HttpMethod.Post, path, body, ct);

    private async Task<(T? Answer, string? Refusal)> ControlAsync<T>(
        HttpMethod method, string path, object? body, CancellationToken ct,
        string refused = "it", bool contextualFailure = false)
    {
        using var request = ControlRequest(method, path, body);
        try
        {
            using var response = await http.SendAsync(request, ct);
            if (response.IsSuccessStatusCode)
            {
                LastError = null;
                return (await response.Content.ReadFromJsonAsync<T>(Json, ct), null);
            }
            var refusal = await response.Content.ReadFromJsonAsync<ApiProblem>(Json, ct);
            return (default, refusal?.Detail is { Length: > 0 } detail ? detail : $"the server refused {refused} ({(int)response.StatusCode})");
        }
        catch (Exception ex) when (ex is HttpRequestException or JsonException or TaskCanceledException)
        {
            LastError = $"{path}: {ex.Message}";
            return (default, contextualFailure ? LastError : ex.Message);
        }
    }

    private static HttpRequestMessage ControlRequest(HttpMethod method, string path, object? body)
    {
        var request = new HttpRequestMessage(method, path);
        request.Headers.Add("X-Abom-Control", "1");
        if (body is not null) request.Content = JsonContent.Create(body);
        return request;
    }

    public Task<MemberFindings?> GetRunFindingsAsync(long id, string repository, string queryId, CancellationToken ct = default) =>
        ReadAsync<MemberFindings>(
            $"api/runs/{id}/results?repository={Uri.EscapeDataString(repository)}&query={Uri.EscapeDataString(queryId)}", ct);

    /// <summary>Whether a run of these versions should store findings, as the server suggests it.</summary>
    public async Task<FindingsSuggestion?> GetFindingsSuggestionAsync(IReadOnlyList<AnalysisQueryRef> queries, CancellationToken ct = default) =>
        queries.Count == 0
            ? null
            : await ReadAsync<FindingsSuggestion>("api/runs/suggestion?" + string.Join("&",
                queries.Select(q => "query=" + Uri.EscapeDataString(q.QueryId + "@" + q.QueryVersion))), ct);

    /// <summary>Makes findings of what a held run kept: the whole run, one member, or the results named in it.</summary>
    public Task<ApiResult<Conversion>> ConvertHeldAsync(
        long run, string repository, IReadOnlyList<long> results, CancellationToken ct = default) =>
        SendAsync<Conversion>(HttpMethod.Post, $"api/runs/{run}/convert", new { repository, results }, ct);

    public Task<ComparisonList?> GetRunComparisonsAsync(long run, CancellationToken ct = default) =>
        ReadAsync<ComparisonList>($"api/runs/{run}/comparisons", ct);

    public Task<Comparison?> GetComparisonAsync(long id, CancellationToken ct = default) =>
        ReadAsync<Comparison>($"api/comparisons/{id}", ct);

    /// <summary>Asks for a run's results to be set against the alerts GitHub holds now.</summary>
    public async Task<ApiResult<Comparison>> StartComparisonAsync(long run, CancellationToken ct = default)
    {
        var result = await SendAsync<Comparison>(HttpMethod.Post, $"api/runs/{run}/comparisons", new { }, ct);
        if (result.Answer is { State: "running" or "pending" } comparison)
        {
            tutorial?.WatchWork($"comparison:{comparison.RowId}", "Wait for the comparison on CodeQL / Runs before starting a tutorial.",
                async token => (await GetComparisonAsync(comparison.RowId, token)) is { } current
                    ? current.State is "pending" or "running" : null);
        }
        return result;
    }

    public Task<FindingTrace?> GetFindingTraceAsync(long id, CancellationToken ct = default) =>
        ReadAsync<FindingTrace>($"api/findings/{id}", ct);

    /// <summary>Carries out a recorded run, answering as soon as it has started.</summary>
    public async Task<ApiResult<AnalysisRun>> ExecuteAnalysisRunAsync(long id, CancellationToken ct = default) =>
        WatchRun(await SendAsync<AnalysisRun>(HttpMethod.Post, $"api/runs/{id}/start", null, ct));

    /// <summary>Moves a version to a stage, answering the catalog the move produced.</summary>
    public Task<ApiResult<QueryCatalog>> AdvanceQueryStageAsync(
        string queryId, string version, string stage, CancellationToken ct = default) =>
        SendAsync<QueryCatalog>(HttpMethod.Post, "api/queries/stage", new { queryId, queryVersion = version, stage }, ct);

    /// <summary>The values one term can take, from the endpoint the catalog named for it.</summary>
    public Task<FilterValueSet?> GetFilterValuesAsync(string endpoint, CancellationToken ct = default) =>
        ReadAsync<FilterValueSet>(endpoint, ct);

    /// <summary>Keeps the predicate under a name, never the tab it came from, so a view does not change meaning when a built-in does.</summary>
    public async Task<ApiResult<List<NamedView>>> SaveViewAsync(
        string name, string predicate, string? presentation = null, CancellationToken ct = default) =>
        await SendAsync<List<NamedView>>(HttpMethod.Put, $"api/views/{Uri.EscapeDataString(name)}",
            string.IsNullOrEmpty(presentation) ? new { predicate } : new { predicate, presentation }, ct);

    public Task<ApiResult<List<NamedView>>> ForgetViewAsync(string name, CancellationToken ct = default) =>
        SendAsync<List<NamedView>>(HttpMethod.Delete, $"api/views/{Uri.EscapeDataString(name)}", null, ct);

    public Task<ApiResult<FindingsPage>> GetFindingsPageAsync(
        string predicate, int top, int offset, string asset = "", string assetKind = "",
        string text = "", CancellationToken ct = default) =>
        GetPageAsync<FindingsPage>("api/findings", ReviewPredicate(predicate, asset, assetKind, text), top, offset, null, false, ct);

    public Task<ApiResult<FindingDetails>> GetFindingReviewAsync(
        long id, string predicate, string asset = "", string assetKind = "",
        long evaluation = 0, CancellationToken ct = default) =>
        GetPageAsync<FindingDetails>($"api/findings/{id}/review",
            ReviewPredicate(predicate, asset, assetKind, "") + (evaluation > 0 ? $"&evaluation={evaluation}" : ""),
            1, 0, null, false, ct);

    private static string ReviewPredicate(string predicate, string asset, string assetKind, string text)
    {
        var parts = new List<string>();
        if (predicate.Length > 0) parts.Add(predicate);
        if (asset.Length > 0)
        {
            parts.Add($"asset={Uri.EscapeDataString(asset)}");
            parts.Add($"assetKind={Uri.EscapeDataString(assetKind)}");
        }
        if (text.Length > 0) parts.Add($"text={Uri.EscapeDataString(text)}");
        return string.Join("&", parts);
    }

    /// <summary>One page sorted and paged by the server; a refusal names the terms this unit cannot answer.</summary>
    public Task<ApiResult<T>> GetPageAsync<T>(
        string path, string predicate, int top, int offset, string? sort, bool desc, CancellationToken ct = default)
    {
        var parts = new List<string> { $"top={top}", $"offset={offset}" };
        if (!string.IsNullOrEmpty(sort))
        {
            parts.Add($"sort={Uri.EscapeDataString(sort)}");
            if (desc) parts.Add("desc=true");
        }
        if (predicate.Length > 0) parts.Add(predicate);
        return SendAsync<T>(HttpMethod.Get, path + "?" + string.Join("&", parts), null, ct);
    }

    private async Task<(T? Answer, string? Refusal)> ReadRefusableAsync<T>(
        string path, Func<Task<HttpResponseMessage>> send, string refused, CancellationToken ct)
    {
        try
        {
            using var response = await send();
            if (response.IsSuccessStatusCode)
            {
                LastError = null;
                return (await response.Content.ReadFromJsonAsync<T>(Json, ct), null);
            }
            var refusal = await response.Content.ReadFromJsonAsync<ApiProblem>(Json, ct);
            return (default, refusal?.Detail is { Length: > 0 } detail ? detail : $"the server refused {refused} ({(int)response.StatusCode})");
        }
        catch (Exception ex) when (ex is HttpRequestException or JsonException or TaskCanceledException)
        {
            LastError = $"{path}: {ex.Message}";
            return (default, null);
        }
    }

    // The key carries slashes of its own, so it is a path rather than escaped; `at` is the only term a node's details apply.
    public Task<NodeDetail?> GetNodeAsync(string key, string at = "", CancellationToken ct = default) =>
        ReadAsync<NodeDetail>($"api/node/{key}" + (at.Length > 0 ? "?" + at : ""), ct);

    public Task<ApiResult<NodeUsesPage>> GetNodeUsesAsync(
        string key, string predicate, int top, int offset, string? sort, bool desc, CancellationToken ct = default) =>
        GetPageAsync<NodeUsesPage>($"api/node/{key}/-/uses", predicate, top, offset, sort, desc, ct);

    /// <summary>A node's figure under the page's terms; a 5xx is a server that cannot draw, which is not yours to fix.</summary>
    public Task<ApiResult<NodeFigure>> GetNodeFigureAsync(string key, string predicate, CancellationToken ct = default) =>
        SendAsync<NodeFigure>(HttpMethod.Get, FigurePath(key, predicate, svg: false), null, ct);

    public static string FigurePath(string key, string predicate, bool svg) =>
        $"api/node/{key}/-/closure{(svg ? ".svg" : "")}" + (predicate.Length > 0 ? "?" + predicate : "");

    public Task<ApiResult<NodeVersionsPage>> GetNodeVersionsAsync(string key, string predicate, CancellationToken ct = default) =>
        GetPageAsync<NodeVersionsPage>($"api/node/{key}/-/versions", predicate, 0, 0, null, false, ct);

    public Task<Me?> ReadMeAsync(CancellationToken ct = default) => ReadAsync<Me>("api/me", ct);

    /// <summary>Ends this browser's session; the identity provider's own session is its to end.</summary>
    public Task<ApiResult<object>> SignOutAsync(CancellationToken ct = default) =>
        SendAsync<object>(HttpMethod.Post, "auth/logout", null, ct);

    public Task<ScopeDecision?> ReadScopeDecisionAsync(CancellationToken ct = default) =>
        ReadAsync<ScopeDecision>("api/owned-scope/decision", ct);

    public async Task<IReadOnlyList<DeclaredAccount>?> ReadOwnedScopeAsync(CancellationToken ct = default) =>
        await ReadAsync<List<DeclaredAccount>>("api/owned-scope", ct);

    /// <summary>Replaces the declaration wholesale with the intended final scope.</summary>
    public Task<ApiResult<List<DeclaredAccount>>> SetOwnedScopeAsync(IReadOnlyList<DeclaredAccount> accounts, CancellationToken ct = default) =>
        SendAsync<List<DeclaredAccount>>(HttpMethod.Put, "api/owned-scope", accounts, ct);

    /// <summary>Turns the declared accounts into repositories.</summary>
    public Task<ApiResult<EnumerationReport>> EnumerateOwnedScopeAsync(CancellationToken ct = default) =>
        SendAsync<EnumerationReport>(HttpMethod.Post, "api/owned-scope/enumerate", null, ct);

    /// <summary>What a candidate declaration would admit and drop, without writing.</summary>
    public Task<ApiResult<ScopePreview>> PreviewOwnedScopeAsync(IReadOnlyList<DeclaredAccount> accounts, CancellationToken ct = default) =>
        SendAsync<ScopePreview>(HttpMethod.Post, "api/owned-scope/preview", accounts, ct);

    /// <summary>How one property key divides the repositories under review.</summary>
    public Task<PropertiesView?> GetPropertiesAsync(string? property = null, CancellationToken ct = default) =>
        ReadAsync<PropertiesView>(string.IsNullOrEmpty(property)
            ? "api/properties"
            : "api/properties?property=" + Uri.EscapeDataString(property), ct);

    /// <summary>A BOM download address that keeps the visible scope.</summary>
    public static string BomDownloadUrl(string format, IEnumerable<string>? roots = null,
        IEnumerable<string>? properties = null, string? mode = null)
    {
        var parts = new List<string> { "format=" + Uri.EscapeDataString(format), "download=true" };
        parts.AddRange((roots ?? []).Select(r => "root=" + Uri.EscapeDataString(r)));
        parts.AddRange((properties ?? []).Select(p => "properties=" + Uri.EscapeDataString(p)));
        if (!string.IsNullOrEmpty(mode)) parts.Add("mode=" + Uri.EscapeDataString(mode));
        return "api/bom?" + string.Join("&", parts);
    }

    public Task<BomSummary?> GetBomSummaryAsync(string root, CancellationToken ct = default) =>
        ReadAsync<BomSummary>($"api/bom?root={Uri.EscapeDataString(root)}&format=summary", ct);

    // The reference may be empty, so it belongs in the query string.
    public Task<NodeUsers?> GetNodeUsersAsync(string key, string reference, CancellationToken ct = default) =>
        ReadAsync<NodeUsers>($"api/node/{key}/-/users?ref={Uri.EscapeDataString(reference)}", ct);

    public async Task<IReadOnlyList<FrontierItem>?> GetFrontierAsync(string? status = null, int top = 500, CancellationToken ct = default) =>
        await ReadAsync<List<FrontierItem>>($"api/frontier?top={top}&status={Uri.EscapeDataString(status ?? string.Empty)}", ct);

    private async Task<T?> ReadAsync<T>(string url, CancellationToken ct) where T : class =>
        (await SendAsync<T>(HttpMethod.Get, url, null, ct)).Answer;

    /// <summary>Every request: timed, <see cref="LastError"/> set, a refusal parsed, a transport failure made <see cref="ApiProblem.Unreachable"/>.</summary>
    private async Task<ApiResult<T>> SendAsync<T>(HttpMethod method, string url, object? body, CancellationToken ct)
    {
        var started = Stopwatch.GetTimestamp();
        var ok = false;
        using var request = new HttpRequestMessage(method, url);
        if (body is not null) request.Content = JsonContent.Create(body);
        try
        {
            using var response = await http.SendAsync(request, ct);
            if (!response.IsSuccessStatusCode)
            {
                var problem = await ProblemOfAsync(response, ct);
                LastError = $"{url}: {problem.Detail}";
                return new(default, problem);
            }
            var answer = response.StatusCode == HttpStatusCode.NoContent
                ? default
                : await response.Content.ReadFromJsonAsync<T>(Json, ct);
            ok = true;
            LastError = null;
            return new(answer, null);
        }
        catch (Exception ex) when (ex is HttpRequestException or JsonException or OperationCanceledException)
        {
            LastError = $"{url}: {ex.Message}";
            return new(default, ApiProblem.Unreachable(ex.Message));
        }
        finally
        {
            Record(url, started, ok);
        }
    }

    /// <summary>The server's problem detail, or where the body is not one, the status alone, said as such.</summary>
    private static async Task<ApiProblem> ProblemOfAsync(HttpResponseMessage response, CancellationToken ct)
    {
        var status = (int)response.StatusCode;
        try
        {
            if (JsonSerializer.Deserialize<ApiProblem>(await response.Content.ReadAsStringAsync(ct), Json) is { Detail.Length: > 0 } problem)
            {
                return problem.Status > 0 ? problem : problem with { Status = status };
            }
        }
        catch (JsonException)
        {
            // A proxy's page, or no body at all, which still has its status.
        }
        return new ApiProblem { Status = status, Detail = $"The server answered {status} without saying why." };
    }

    private void Record(string url, long started, bool ok)
    {
        _recent.Add(new FetchTiming(url, (long)Stopwatch.GetElapsedTime(started).TotalMilliseconds, ok));
        if (_recent.Count > RecentFetchLimit)
        {
            _recent.RemoveRange(0, _recent.Count - RecentFetchLimit);
        }
    }

    /// <summary>The newest failure, with the address it was asked at; null after a success.</summary>
    public string? LastError { get; private set; }

    /// <summary>How many recent fetches are kept, so an interface that polls forever does not leak them.</summary>
    public const int RecentFetchLimit = 64;

    private readonly List<FetchTiming> _recent = [];

    /// <summary>Browser-observed API waits, oldest first.</summary>
    public IReadOnlyList<FetchTiming> RecentFetches => _recent;
}

/// <summary>One fetch, as the browser experienced it.</summary>
/// <param name="Url">The endpoint asked for, relative to the API root.</param>
/// <param name="Milliseconds">Wall time from request to parsed result.</param>
/// <param name="Ok">False when the fetch failed, which is still a wait worth seeing.</param>
public readonly record struct FetchTiming(string Url, long Milliseconds, bool Ok);
