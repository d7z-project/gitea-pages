serve(request => {
    const db = kv.repo("self", "visits");
    let value = db.get("key") ?? "0";
    if (request.mountPath.endsWith("/put")) {
        value = String(Number(value) + 1);
        db.set("key", value);
    }
    return http.text("current value: " + value);
});
