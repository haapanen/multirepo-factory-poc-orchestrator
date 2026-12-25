using System.Text.Json;

/// <summary>Where a service runs from: a local checkout when <see cref="Path"/> is set, otherwise an image.</summary>
record ServiceSource(string Image, string Tag, string? Path, int? Port)
{
    public override string ToString() =>
        Path is null ? $"container {Image}:{Tag}" : $"local {System.IO.Path.GetFileName(Path)}";
}

/// <summary>Reads services.json (shared) and .devtool/state.json (this developer's choices, written by devtool).</summary>
class Workspace
{
    private record ServicesFile(ServiceEntry[] Services);
    private record ServiceEntry(string Name, string Image, int? Port);
    private record StateFile(Dictionary<string, StateEntry> Services);
    private record StateEntry(string? Path, string? Tag);

    private readonly Dictionary<string, ServiceSource> _sources;

    /// <summary>Name of a temporary stack, set by devtool. Null for the stack a developer runs with `up`.</summary>
    public string? Stack { get; } = Environment.GetEnvironmentVariable("DEVTOOL_STACK");

    public Workspace(string root)
    {
        var services = Read<ServicesFile>(Path.Combine(root, "services.json"));
        var statePath = Path.Combine(root, ".devtool", "state.json");
        var state = File.Exists(statePath) ? Read<StateFile>(statePath).Services : [];

        // Moves every fixed port, so a temporary stack can run next to another one.
        var portOffset = int.Parse(Environment.GetEnvironmentVariable("DEVTOOL_PORT_OFFSET") ?? "0");

        _sources = services.Services.ToDictionary(s => s.Name, s =>
        {
            var choice = state.GetValueOrDefault(s.Name);
            var path = choice?.Path is { } p ? Path.GetFullPath(p, root) : null;
            if (path is not null && !Directory.Exists(path))
                throw new DirectoryNotFoundException(
                    $"'{s.Name}' is set to run from {path}, which does not exist. Run ./devtool to pick another source.");
            return new ServiceSource(s.Image, choice?.Tag ?? "latest", path, s.Port + portOffset);
        });
    }

    public ServiceSource this[string service] => _sources[service];

    private static T Read<T>(string path) =>
        JsonSerializer.Deserialize<T>(File.ReadAllText(path), JsonSerializerOptions.Web)
        ?? throw new InvalidDataException($"{path} is empty.");
}
