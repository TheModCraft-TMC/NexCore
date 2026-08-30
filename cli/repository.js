export function normalizeRepository(value) {
    if (!value) return "";

    let repository = String(value).trim();
    repository = repository.replace(/^git@github\.com:/i, "");
    repository = repository.replace(/^ssh:\/\/git@github\.com\//i, "");
    repository = repository.replace(/^https?:\/\/github\.com\//i, "");
    repository = repository.replace(/^github\.com\//i, "");
    repository = repository.replace(/\.git$/i, "").replace(/^\/+|\/+$/g, "");

    return /^[^/\s]+\/[^/\s]+$/.test(repository)
        ? repository.toLowerCase()
        : "";
}

export function branchFromRef(ref) {
    const prefix = "refs/heads/";
    return typeof ref === "string" && ref.startsWith(prefix)
        ? ref.slice(prefix.length)
        : "";
}
