const app = http.router();

app.get("/stream", async function() {
    const { stream, response } = http.sse();

    void (async function() {
        let lastSent = 0;
        try {
            while (!stream.closed) {
                const message = await versionEvent.load("messages");
                const wait = lastSent + 1000 - Date.now();
                if (wait > 0) await new Promise(resolve => setTimeout(resolve, wait));
                if (stream.closed) {
                    break;
                }
                await stream.send(message, { event: "message" });
                lastSent = Date.now();
            }
        } catch (_) {
            if (!stream.closed) {
                stream.close();
            }
        }
    })();

    return response;
});

app.post("/publish", async function(request) {
    const form = await http.read(request, "form");
    const message = typeof form.message === "string" ? form.message.trim() : "";
    if (!message) {
        return http.error(400, "message is required");
    }

    await versionEvent.put("messages", JSON.stringify({
        message,
        version: page.meta.version.slice(0, 7),
        at: new Date().toISOString(),
    }));
    return http.noContent();
});

serve(app);
