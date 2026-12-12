const app = http.router();
const workspaceName = "workspace";
const root = storage.child(workspaceName);

/** @param {string | null} raw */
function cleanPath(raw, allowRoot = true) {
    const value = String(raw || "").replace(/\\/g, "/").replace(/^\/+|\/+$/g, "");
    if (!value) {
        if (allowRoot) {
            return "";
        }
        throw new Error("path is required");
    }
    const parts = value.split("/");
    for (const part of parts) {
        if (!part || part === "." || part === "..") {
            throw new Error("invalid path");
        }
    }
    return value;
}

/** @param {string} target */
function splitParent(target) {
    const index = target.lastIndexOf("/");
    return {
        parent: index < 0 ? "" : target.slice(0, index),
        name: target.slice(index + 1),
    };
}

/** @param {string} current */
async function listDirectory(current) {
    const entries = await root.readdir(current, { withFileTypes: true });
    const items = entries.map(entry => ({
        name: entry.name,
        path: entry.path,
        type: entry.isDirectory() ? "dir" : "file",
        size: entry.size,
        modTime: entry.modTime,
    }));

    items.sort((a, b) => {
        if (a.type !== b.type) {
            return a.type === "dir" ? -1 : 1;
        }
        return a.name.localeCompare(b.name);
    });

    return {
        path: current,
        parent: splitParent(current).parent,
        items,
    };
}

app.get("/config", function() {
    return http.json({
        maxUploadBytes: Math.min(page.limits.maxRequestBodyBytes, page.limits.maxBufferBytes),
    });
});

app.get("/list", async (_, { query }) => {
    const current = cleanPath(query.get("path"));
    if (!current) await storage.mkdir(workspaceName, { recursive: true });
    return http.json(await listDirectory(current));
});

app.post("/directories", async function(request) {
    const body = await request.json();
    const base = cleanPath(body?.path, true);
    const name = cleanPath(body?.name, false);
    const fullPath = base ? `${base}/${name}` : name;
    await root.mkdir(fullPath, { recursive: true });
    return http.json(await listDirectory(base), { status: 201 });
});

app.delete("/directories", async (_, { query }) => {
    const current = cleanPath(query.get("path"), false);
    const { parent } = splitParent(current);
    await root.rm(current, { recursive: true, force: true });
    return http.json(await listDirectory(parent));
});

app.post("/upload", async (request, { query }) => {
    const base = cleanPath(query.get("path"));
    const rawName = query.get("name") || request.headers.get("x-file-name");
    const name = cleanPath(rawName, false);
    const fullPath = base ? `${base}/${name}` : name;
    const body = await request.bytes();
    await root.writeFile(fullPath, body, { mkdir: true });
    return http.json(await listDirectory(base), { status: 201 });
});

app.get("/download", async (_, { query }) => {
    const target = cleanPath(query.get("path"), false);
    const { name } = splitParent(target);
    const body = await root.readFile(target);
    const encodedName = encodeURIComponent(name).replace(/['()*]/g, char => "%" + char.charCodeAt(0).toString(16).toUpperCase());
    return new Response(body, {
        headers: {
            "content-type": "application/octet-stream",
            "content-disposition": `attachment; filename*=UTF-8''${encodedName}`,
        },
    });
});

app.delete("/file", async (_, { query }) => {
    const target = cleanPath(query.get("path"), false);
    const { parent } = splitParent(target);
    await root.unlink(target);
    return http.json(await listDirectory(parent));
});

app.post("/rename", async function(request) {
    const body = await request.json();
    const source = cleanPath(body?.path, false);
    const { parent } = splitParent(source);
    const nextName = cleanPath(body?.name, false);
    const target = parent ? `${parent}/${nextName}` : nextName;
    await root.rename(source, target);
    return http.json(await listDirectory(parent));
});

serve(app);
