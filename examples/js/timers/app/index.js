serve(async function() {
    for (let second = 1; second <= 5; second++) {
        await new Promise(resolve => setTimeout(resolve, 1000));
        console.log("tick", second);
    }
    return http.text("event loop demo finished");
});
