serve(function(request) {
    const { socket, response } = upgradeWebSocket(request);
    let sending = Promise.resolve();
    socket.addEventListener("message", (event) => {
        const reply = typeof event.data === "string" ? "ECHO: " + event.data : event.data;
        sending = sending.then(async () => {
            if (socket.readyState === socket.OPEN) await socket.send(reply);
        }).catch(() => {
            if (socket.readyState === socket.OPEN) socket.close(1011);
        });
    });
    return response;
});
