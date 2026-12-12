const app = http.router();

app.get("/", request => {
    const cookieText = (http.cookie(request, "demo") ?? "(none)")
        .replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");

    return http.html(`<!doctype html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>HTTP Helpers</title>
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
<h1>HTTP Helpers</h1>
<p>Current demo cookie: <strong>${cookieText}</strong></p>
<ul>
    <li><a href="${request.mountPath}/set-cookie">/helpers/set-cookie</a></li>
    <li><a href="${request.mountPath}/clear-cookie">/helpers/clear-cookie</a></li>
    <li><a href="${request.mountPath}/read-cookie">/helpers/read-cookie</a></li>
    <li><a href="${request.mountPath}/headers">/helpers/headers</a></li>
    <li><a href="${request.mountPath}/redirect">/helpers/redirect</a></li>
    <li><a href="${request.mountPath}/error">/helpers/error</a></li>
    <li><a href="${request.mountPath}/no-content">/helpers/no-content</a></li>
    <li><a href="${request.mountPath}/method">GET /helpers/method</a> returns 405 because only PUT is registered.</li>
</ul>
<form action="${request.mountPath}/echo" method="post">
    <label for="message">Message</label>
    <input id="message" name="message" value="hello helpers">
    <button type="submit">POST /helpers/echo</button>
</form>
</body>
</html>`);
});

app.get("/set-cookie", () => {
    return http.setCookie(http.text("cookie set"), "demo", "hello", {
        path: "/",
        httpOnly: true,
    });
});

app.get("/clear-cookie", () => {
    return http.clearCookie(http.text("cookie cleared"), "demo", {
        path: "/",
        httpOnly: true,
    });
});

app.get("/read-cookie", request => {
    return http.json(http.cookie(request));
});

app.post("/echo", async request => {
    return http.json({
        body: await http.read(request, "form"),
    });
});

app.get("/headers", () => {
    return http.withHeaders(http.text("extra headers"), {
        "x-demo": "helpers",
    });
});

app.get("/redirect", request => {
    return http.redirect(request.mountPath);
});

app.get("/error", () => {
    return http.error(418, "short and stout");
});

app.get("/no-content", () => {
    return http.noContent();
});

app.put("/method", () => {
    return http.text("PUT ok");
});

serve(app);
