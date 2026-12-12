let heartbeats = 0

page.onActivate(signal => {
    setInterval(() => {
        if (!signal.aborted) heartbeats++
    }, 1000)
})

serve(() => http.json({ heartbeats }))
