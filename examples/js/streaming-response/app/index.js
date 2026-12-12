serve(() => {
    const { response, stream } = http.stream({
        headers: {
            "Content-Type": "text/plain; charset=utf-8",
            "Cache-Control": "no-store",
        },
    });

    void (async () => {
        try {
            await stream.ready();
            for (let i = 1; i <= 3; i++) {
                if (i > 1) await new Promise(resolve => setTimeout(resolve, 1000));
                await stream.write(`chunk-${i}\n`);
            }
        } finally {
            await stream.close();
        }
    })();

    return response;
});
