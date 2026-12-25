var builder = DistributedApplication.CreateBuilder(args);
var root = Path.GetFullPath("..", builder.AppHostDirectory);
var workspace = new Workspace(root);

// Persistent, so switching a service does not restart the database or lose data.
var db = builder.AddPostgres("postgres")
    .WithDataVolume("multirepo-poc-postgres")
    .WithLifetime(ContainerLifetime.Persistent)
    // Lets `devtool down` find the container that belongs to this checkout.
    .WithContainerRuntimeArgs("--label", $"multirepo-poc.root={root}")
    .AddDatabase("todos");

var api = AddApi(workspace["api"]);
AddBackgroundService(workspace["background-service"]);
AddFrontend(workspace["frontend"]);

builder.Build().Run();

// Each service is either a project in a local checkout or a prebuilt image. Both variants share the
// resource name and a Configure function, so the rest of the system cannot tell them apart.

IResourceBuilder<IResourceWithEndpoints> AddApi(ServiceSource source)
{
    return source.Path is { } path
        ? Configure(builder.AddDotnetProject("api", Path.Combine(path, "src/TodoApi/TodoApi.csproj")))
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
        Configure(builder.AddDotnetProject("background-service", Path.Combine(path, "src/TodoArchiver/TodoArchiver.csproj")));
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
        Configure(builder.AddDotnetProject("frontend", Path.Combine(path, "src/Gateway/Gateway.csproj")))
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

IResourceBuilder<ContainerResource> AddImage(string name, ServiceSource source) =>
    builder.AddContainer(name, source.Image, source.Tag).WithOtlpExporter();
