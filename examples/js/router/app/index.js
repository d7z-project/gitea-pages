const app = http.router();

app.get("/", request => {
    return http.html(`
<!doctype html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>Router Example</title>
    <style>
        :root { color-scheme: light dark; font: 1rem/1.5 system-ui, sans-serif; }
        body { max-width: 40rem; margin: 2rem auto; padding: 0 1rem; overflow-wrap: anywhere; }
        h1 { font-size: clamp(1.6rem, 5vw, 2rem); line-height: 1.2; }
        ul { padding-left: 1.25rem; }
        li { margin-block: .6rem; }
        form { display: grid; max-width: 24rem; gap: .5rem; margin-top: 1.5rem; }
        input, button { font: inherit; min-width: 0; padding: .6rem; }
        button { cursor: pointer; }
    </style>
</head>
<body>
<h1>Router Example</h1>
<ul>
    <li><a href="${request.mountPath}/hello">/api/hello</a></li>
    <li><a href="${request.mountPath}/users/42?tab=profile">/api/users/42?tab=profile</a></li>
    <li><a href="${request.mountPath}/missing">/api/missing</a></li>
</ul>
<form action="${request.mountPath}/echo" method="post">
    <label for="message">Message</label>
    <input id="message" name="message" value="hello router">
    <button type="submit">POST /api/echo</button>
</form>
</body>
</html>
`);
});

app.get("/hello", () => {
    return http.text("hello from router");
});

app.get("/users/:id", (request, ctx) => {
    return http.json({
        id: ctx.params.id,
        tab: ctx.query.get("tab"),
        method: request.method,
        repo: page.meta.repo,
    });
});

app.post("/echo", async (request) => {
    const body = await http.read(request, "form");
    return http.json({
        ok: true,
        body,
    });
});

app.all("/*", () => {
    return http.notFound("router example: route not found");
});

serve(app);
