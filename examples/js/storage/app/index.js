/** @param {StorageStat} info */
function describeFile(info) {
    return { ...info, isFile: info.isFile(), isDirectory: info.isDirectory() };
}

serve(async function(request) {
    const path = request.routePath;
    const notes = storage.child("notes");

    if (path === "/write") {
        const current = await notes.exists("hello.txt")
            ? await notes.readFile("hello.txt", "utf8")
            : "";
        const next = current ? current + "\nupdated" : "created";
        await notes.writeFile("hello.txt", next, { mkdir: true });
    }

    if (path === "/manage") {
        for (const name of ["draft.txt", "draft.copy.txt", "draft-final.txt"]) {
            await notes.rm(name, { force: true });
        }
        await notes.writeFile("draft.txt", "draft", { mkdir: true });
        await notes.copyFile("draft.txt", "draft.copy.txt");
        const copy = await notes.readFile("draft.copy.txt", "utf8");
        await notes.rename("draft.copy.txt", "draft-final.txt");

        const files = await notes.readdir(undefined, { withFileTypes: true });
        const entries = files.map(describeFile);

        await notes.rm("draft.txt", { force: true });
        await notes.rm("draft-final.txt", { force: true });

        return Response.json({
            copy,
            stat: entries.find(entry => entry.name === "draft-final.txt"),
            entries,
        });
    }

    if (path === "/stream") {
        const writer = notes.openWritable("stream.txt", { mkdir: true });
        await writer.write("first line\n");
        await writer.write("second line\n");
        await writer.close();

        const reader = notes.openReadable("stream.txt", { offset: 6 });
        const chunks = [];
        while (true) {
            const part = await reader.read({ size: 8 });
            if (part.done) {
                break;
            }
            chunks.push(new TextDecoder().decode(part.value));
        }
        await reader.close();

        return Response.json({
            path: "notes/stream.txt",
            fromOffset: chunks.join(""),
        });
    }

    if (path !== "/" && path !== "/write") return http.notFound();
    const exists = await notes.exists("hello.txt");
    const content = exists ? await notes.readFile("hello.txt", "utf8") : "";
    const files = exists ? notes.readdirSync().sort() : [];

    return Response.json({
        exists,
        content,
        files,
        stat: exists ? describeFile(notes.statSync("hello.txt")) : null,
    });
});
