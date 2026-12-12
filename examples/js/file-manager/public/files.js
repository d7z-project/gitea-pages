const workspace = document.querySelector(".workspace");
const entries = document.getElementById("entries");
const output = document.getElementById("output");
const status = document.getElementById("status");
const up = document.getElementById("go-parent");
const uploadForm = document.getElementById("upload-form");
const directoryForm = document.getElementById("directory-form");
const uploadFile = document.getElementById("upload-file");
const directoryName = document.getElementById("directory-name");
const dateFormat = new Intl.DateTimeFormat("zh-CN", {dateStyle: "medium", timeStyle: "short"});
let directory = {path: "", parent: ""};
let uploadLimit = 0;

function formatBytes(bytes) {
    const units = ["B", "KiB", "MiB", "GiB"];
    let unit = 0;
    while (bytes >= 1024 && unit < units.length - 1) {
        bytes /= 1024;
        unit++;
    }
    return `${bytes.toFixed(unit > 0 && bytes < 10 ? 1 : 0)} ${units[unit]}`;
}

function fileURL(endpoint, params) {
    return `./files/${endpoint}?${new URLSearchParams(params)}`;
}

async function request(url, options) {
    const response = await fetch(url, options);
    if (!response.ok) {
        throw new Error(`请求失败（HTTP ${response.status}）`);
    }
    return response.json();
}

function showDirectory(payload) {
    directory = payload;
    document.getElementById("current-path").textContent = `/${payload.path}`;
    document.getElementById("empty").hidden = payload.items.length > 0;
    output.textContent = JSON.stringify(payload, null, 2);
    entries.replaceChildren();
    for (const [index, item] of payload.items.entries()) {
        const row = document.createElement("li");
        row.className = "entry";
        const info = document.createElement("div");
        info.className = "entry-info";
        const name = document.createElement("code");
        name.className = "entry-name";
        name.textContent = item.name;
        const meta = document.createElement("small");
        meta.className = "meta";
        const date = new Date(item.modTime);
        const kind = item.type === "dir" ? "目录" : formatBytes(item.size);
        meta.textContent = Number.isNaN(date.valueOf()) ? kind : `${kind} · ${dateFormat.format(date)}`;
        info.append(name, meta);

        const actions = document.createElement("div");
        actions.className = "actions";
        const button = (label, action) => {
            const node = document.createElement("button");
            node.type = "button";
            node.textContent = label;
            node.dataset.action = action;
            node.dataset.index = index;
            return node;
        };
        if (item.type === "dir") {
            actions.append(button("打开", "open"));
        } else {
            const download = document.createElement("a");
            download.className = "button";
            download.href = fileURL("download", {path: item.path});
            download.textContent = "下载";
            actions.append(download, button("重命名", "rename"));
        }
        const remove = button("删除", "delete");
        remove.className = "danger";
        actions.append(remove);
        row.append(info, actions);
        entries.append(row);
    }
}

async function run(operation, success = "") {
    if (workspace.inert) return;
    workspace.inert = true;
    workspace.setAttribute("aria-busy", "true");
    status.hidden = true;
    status.removeAttribute("data-error");
    try {
        showDirectory(await operation());
        if (success) {
            status.textContent = success;
            status.hidden = false;
        }
    } catch (error) {
        status.textContent = error.message;
        status.setAttribute("data-error", "");
        status.hidden = false;
    } finally {
        workspace.inert = false;
        workspace.removeAttribute("aria-busy");
        up.disabled = !directory.path;
    }
}

const list = (path) => request(fileURL("list", {path}));
const postJSON = (endpoint, body) => request(`./files/${endpoint}`, {
    method: "POST",
    headers: {"content-type": "application/json"},
    body: JSON.stringify(body),
});

entries.addEventListener("click", (event) => {
    const target = event.target.closest("button[data-action]");
    if (!target) return;
    const item = directory.items[Number(target.dataset.index)];
    switch (target.dataset.action) {
        case "open":
            void run(() => list(item.path));
            break;
        case "rename": {
            const name = window.prompt("输入新文件名", item.name)?.trim();
            if (name) void run(() => postJSON("rename", {path: item.path, name}), "已重命名。");
            break;
        }
        case "delete": {
            const isDirectory = item.type === "dir";
            const message = isDirectory ? `删除目录“${item.name}”及其内容？` : `删除文件“${item.name}”？`;
            if (!window.confirm(message)) return;
            void run(() => request(fileURL(isDirectory ? "directories" : "file", {path: item.path}), {
                method: "DELETE",
            }), "已删除。");
        }
    }
});

up.addEventListener("click", () => void run(() => list(directory.parent)));
document.getElementById("refresh").addEventListener("click", () => void run(() => list(directory.path)));

directoryForm.addEventListener("submit", (event) => {
    event.preventDefault();
    const name = directoryName.value.trim();
    if (!name) return;
    void run(async () => {
        const result = await postJSON("directories", {path: directory.path, name});
        directoryForm.reset();
        return result;
    }, "已创建目录。");
});

uploadForm.addEventListener("submit", (event) => {
    event.preventDefault();
    const file = uploadFile.files[0];
    if (!file) return;
    void run(async () => {
        if (uploadLimit > 0 && file.size > uploadLimit) {
            throw new Error(`文件大小 ${formatBytes(file.size)}，超过上传限制 ${formatBytes(uploadLimit)}。`);
        }
        const result = await request(fileURL("upload", {path: directory.path, name: file.name}), {
            method: "POST",
            headers: {"content-type": file.type || "application/octet-stream"},
            body: file,
        });
        uploadForm.reset();
        return result;
    }, "已上传文件。");
});

void request("./files/config").then((payload) => {
    uploadLimit = payload.maxUploadBytes;
    document.getElementById("upload-limit").textContent = `单次上传上限 ${formatBytes(uploadLimit)}`;
}).catch(() => {
    document.getElementById("upload-limit").textContent = "无法读取上传上限。";
});
void run(() => list(""));
