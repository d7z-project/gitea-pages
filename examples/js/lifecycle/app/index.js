let heartbeats = 0

page.onActivate(signal => {
    setInterval(() => {
        if (!signal.aborted) heartbeats++
    }, 1000)
})

serve(request => {
    const status = page.status()
    return http.json({
        heartbeats,
        service: page.service.name,
        runtime: page.service.runtime,
        limits: page.limits,
        current: status.current,
        sitePath: request.sitePath,
        requestId: request.requestId,
    })
})
