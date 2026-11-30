using Abom.WebAssembly;
using Abom.WebAssembly.Services;
using Microsoft.AspNetCore.Components.Web;
using Microsoft.AspNetCore.Components.WebAssembly.Hosting;
using MudBlazor.Services;

var builder = WebAssemblyHostBuilder.CreateDefault(args);
builder.RootComponents.Add<App>("#app");
builder.RootComponents.Add<HeadOutlet>("head::after");

builder.Services.AddScoped<TutorialService>();
builder.Services.AddScoped<ControlAnswers>();
builder.Services.AddScoped(sp => new HttpClient(new ControlRequestHandler(sp.GetRequiredService<TutorialService>(),
    sp.GetRequiredService<ControlAnswers>())
{
    InnerHandler = new SignInRequestHandler(sp.GetRequiredService<Microsoft.AspNetCore.Components.NavigationManager>())
    {
        InnerHandler = new HttpClientHandler(),
    },
}) { BaseAddress = new Uri(builder.HostEnvironment.BaseAddress) });
builder.Services.AddScoped<AbomApi>();
builder.Services.AddScoped<InstanceService>();
builder.Services.AddScoped<ThemeService>();
builder.Services.AddScoped<AccountService>();
builder.Services.AddScoped<RoleService>();
builder.Services.AddScoped<DeclarationService>();
builder.Services.AddScoped<DeclarationDraft>();
// Shared so every surface reads and acts on the same scope.
builder.Services.AddSingleton<ScopeService>();
// Shared so open surfaces refresh on one follow cadence.
builder.Services.AddSingleton<FollowService>();
builder.Services.AddSingleton<RunDraft>();
builder.Services.AddSingleton<RequestDraft>();
builder.Services.AddMudServices();

await builder.Build().RunAsync();
