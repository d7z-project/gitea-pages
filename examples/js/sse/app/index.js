serve(function() {
    const { stream, response } = http.sse();

    void (async () => {
        try {
            for (let i = 1; i <= 5; i++) {
                if (i > 1) await new Promise(resolve => setTimeout(resolve, 1000));
                await stream.send(JSON.stringify({
                    id: i,
                    time: new Date().toISOString(),
                    message: `tick-${i}`,
                }), {
                    event: "message",
                    id: String(i),
                });
            }
        } finally {
            stream.close();
        }
    })();

    return response;
});
