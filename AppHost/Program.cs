var builder = DistributedApplication.CreateBuilder(args);
var root = Path.GetFullPath("..", builder.AppHostDirectory);
var workspace = new Workspace(root);

var postgres = builder.AddPostgres("postgres");
if (workspace.Stack is null)
    // Persistent, so switching a service does not restart the database or lose data.
    postgres.WithDataVolume("multirepo-factory-poc-postgres")
        .WithLifetime(ContainerLifetime.Persistent)
        // Lets `devtool down` find the container that belongs to this checkout.
        .WithContainerRuntimeArgs("--label", $"multirepo-factory-poc.root={root}");
else
    // A temporary stack keeps its data in memory, so it starts empty and leaves no volume behind.
    AddStackLabels(postgres).WithContainerRuntimeArgs("--tmpfs", "/var/lib/postgresql");
var db = postgres.AddDatabase("todos");

var api = AddApi(workspace["api"]);
AddBackgroundService(workspace["background-service"]);
AddFrontend(workspace["frontend"]);

builder.Build().Run();

// Each service is either a project in a local checkout or a prebuilt image. Both variants share the
// resource name and a Configure function, so the rest of the system cannot tell them apart.

IResourceBuilder<IResourceWithEndpoints> AddApi(ServiceSource source)
{
    return source.Path is { } path
        ? Configure(AddProject("api", Path.Combine(path, "src/TodoApi")).WithHttpEndpoint(env: "ASPNETCORE_HTTP_PORTS"))
        : Configure(AddImage("api", source).WithHttpEndpoint(targetPort: 8080));

    IResourceBuilder<T> Configure<T>(IResourceBuilder<T> resource)
        where T : IResourceWithEnvironment, IResourceWithEndpoints, IResourceWithWaitSupport => resource
        .WithEnvironment("SERVICE_SOURCE", source.ToString())
        .WithEndpoint("http", e => e.Port = source.Port)
        .WithReference(db).WaitFor(db)
        .WithHttpHealthCheck("/health");
}

void AddBackgroundService(ServiceSource source)
{
    if (source.Path is { } path)
        Configure(AddProject("background-service", Path.Combine(path, "src/TodoArchiver")));
    else
        Configure(AddImage("background-service", source));

    void Configure<T>(IResourceBuilder<T> resource)
        where T : IResourceWithEnvironment, IResourceWithWaitSupport => resource
        .WithReference(api.GetEndpoint("http")).WaitFor(api);
}

void AddFrontend(ServiceSource source)
{
    if (source.Path is { } path)
    {
        var vite = builder.AddViteApp("frontend-vite", Path.Combine(path, "client"));
        Configure(AddProject("frontend", Path.Combine(path, "src/Gateway")).WithHttpEndpoint(env: "ASPNETCORE_HTTP_PORTS"))
            .WithEnvironment("DevServerUrl", vite.GetEndpoint("http"))
            .WaitFor(vite);
    }
    else
    {
        Configure(AddImage("frontend", source).WithHttpEndpoint(targetPort: 8080));
    }

    IResourceBuilder<T> Configure<T>(IResourceBuilder<T> resource)
        where T : IResourceWithEnvironment, IResourceWithEndpoints, IResourceWithWaitSupport => resource
        .WithEnvironment("SERVICE_SOURCE", source.ToString())
        .WithEndpoint("http", e => e.Port = source.Port)
        .WithReference(api.GetEndpoint("http")).WaitFor(api)
        .WithHttpHealthCheck("/health");
}

// Runs with `dotnet watch`, so saved changes are applied to the running service, or restart it when they
// cannot be. Do not add --no-hot-reload: on a restart it orphans the old process, which keeps the port.
IResourceBuilder<ExecutableResource> AddProject(string name, string directory) =>
    builder.AddExecutable(name, "dotnet", directory, "watch", "--non-interactive", "run", "--no-launch-profile")
        .WithEnvironment("ASPNETCORE_ENVIRONMENT", "Development")
        .WithEnvironment("DOTNET_ENVIRONMENT", "Development")
        .WithEnvironment("DOTNET_WATCH_SUPPRESS_BROWSER_REFRESH", "1")
        .WithEnvironment("DOTNET_WATCH_RESTART_ON_RUDE_EDIT", "1")
        .WithOtlpExporter();

IResourceBuilder<ContainerResource> AddImage(string name, ServiceSource source) =>
    AddStackLabels(builder.AddContainer(name, source.Image, source.Tag).WithOtlpExporter());

// Lets devtool collect the logs of a temporary stack, and remove whatever is left of it.
IResourceBuilder<T> AddStackLabels<T>(IResourceBuilder<T> container) where T : ContainerResource =>
    workspace.Stack is null ? container : container.WithContainerRuntimeArgs(
        "--label", $"devtool.stack={workspace.Stack}", "--label", $"devtool.service={container.Resource.Name}");
