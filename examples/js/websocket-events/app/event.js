serve(function(request) {
    const name = new URL(request.url).searchParams.get("name")?.trim();
    if (!name) throw new Error("Missing or empty name parameter");

    const { socket, response } = upgradeWebSocket(request);

    void (async () => {
        let lastSent = 0;
        try {
            while (socket.readyState < socket.CLOSING) {
                const message = await event.load("messages");
                const wait = lastSent + 1000 - Date.now();
                if (wait > 0) await new Promise(resolve => setTimeout(resolve, wait));
                await socket.send(message);
                lastSent = Date.now();
            }
        } catch {
            if (socket.readyState === socket.OPEN) socket.close(1011);
        }
    })();

    let publishing = Promise.resolve();
    socket.addEventListener("message", (evt) => {
        const data = typeof evt.data === "string" ? evt.data : "";
        const message = data.trim();
        if (message) {
            publishing = publishing.then(async () => {
                if (socket.readyState !== socket.OPEN) return;
                await event.put("messages", JSON.stringify({ name, data: message }));
            }).catch(() => {
                if (socket.readyState === socket.OPEN) socket.close(1011);
            });
        }
    });

    return response;
});
