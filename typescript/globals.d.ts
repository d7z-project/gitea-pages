declare global {
    interface Blob {
        /** Reads the blob payload as a Uint8Array. */
        bytes(): Promise<Uint8Array<ArrayBuffer>>;
    }

    interface Request {
        /** Claims the request body when the runtime accepts the read. */
        bytes(): Promise<Uint8Array<ArrayBuffer>>;
        /** Resolved client IP after trusted-proxy processing. */
        readonly ip: string;
        /** Alias of {@link Request.ip}. */
        readonly RemoteIP: string;
    }

    /** Incoming request passed to a Pages handler, including its route mount. */
    interface PageRequest extends Request {
        /** Path relative to the selected service mount for an incoming request. */
        readonly routePath: string;
        /** Incoming mount including the repository prefix. Empty at the host root. */
        readonly mountPath: string;
        /** Site root on this host, including the trailing slash. */
        readonly sitePath: string;
        /** Address selected by the Pages router. */
        readonly domainType: "default" | "custom" | "preview";
        /** Server-generated identifier shared with the X-Request-ID response header. */
        readonly requestId: string;
        clone(): PageRequest;
    }

    interface Response {
        /** Claims the response body when the runtime accepts the read. */
        bytes(): Promise<Uint8Array<ArrayBuffer>>;
    }

    /** Basic page handler function registered through {@link serve}. */
    type RequestHandler = (request: PageRequest) => Response | Promise<Response>;

    /** Object-style page handler that exposes a fetch method. */
    interface FetchHandlerObject {
        fetch(request: PageRequest): Response | Promise<Response>;
    }

    /** Supported handler shapes for the Goja runtime. */
    type PageHandler = RequestHandler | FetchHandlerObject;

    /** Registers the page entry handler for the current script. */
    function serve(handler: PageHandler): void;

    /** Route match context passed to handlers created with {@link http.router}. */
    interface RouteContext {
        /** Named params extracted from `:name` segments in the route pattern. */
        params: Record<string, string>;
        /** Parsed query string of the current request URL. */
        query: URLSearchParams;
        /** Parsed current request URL. */
        url: URL;
    }

    /** Router handler with access to route params and parsed URL data. */
    type RouteHandler = (request: PageRequest, ctx: RouteContext) => Response | Promise<Response>;

    /** Lightweight router helper for Goja handlers. */
    interface Router {
        /** Registers a route for a specific HTTP method. */
        on(method: string, path: string, handler: RouteHandler): Router;
        /** Registers a route for any HTTP method. */
        all(path: string, handler: RouteHandler): Router;
        get(path: string, handler: RouteHandler): Router;
        post(path: string, handler: RouteHandler): Router;
        put(path: string, handler: RouteHandler): Router;
        patch(path: string, handler: RouteHandler): Router;
        delete(path: string, handler: RouteHandler): Router;
        options(path: string, handler: RouteHandler): Router;
        head(path: string, handler: RouteHandler): Router;
        /** Dispatches a request through the registered routes. */
        fetch(request: PageRequest): Promise<Response>;
        /** Alias of {@link Router.fetch}. */
        handle(request: PageRequest): Promise<Response>;
    }

    interface CookieOptions {
        domain?: string;
        path?: string;
        sameSite?: string;
        httpOnly?: boolean;
        secure?: boolean;
    }

    /** Convenience helpers exposed as the global {@link http} object. */
    interface HttpHelpers {
        /** Creates a plain-text response with UTF-8 content type. */
        text(body: string, init?: ResponseInit): Response;
        /** Creates an HTML response with UTF-8 content type. */
        html(body: string, init?: ResponseInit): Response;
        /** Creates a JSON response. */
        json(data: unknown, init?: ResponseInit): Response;
        /** Reads and parses the request body using a simple mode hint. */
        read<T = unknown>(request: Request, kind: "json"): Promise<T>;
        read(request: Request, kind: "form"): Promise<Record<string, string>>;
        read(request: Request, kind: "text"): Promise<string>;
        read(request: Request, kind: "bytes"): Promise<ArrayBuffer>;
        read<T = unknown>(request: Request, kind?: string): Promise<T | string | ArrayBuffer | Record<string, string>>;
        /** Defaults to 302. Invalid redirect statuses throw a TypeError. */
        redirect(location: string, status?: 301 | 302 | 303 | 307 | 308): Response;
        /** Creates a text error response with the given HTTP status. */
        error(status: number, message?: string): Response;
        /** Creates an empty 204 response. */
        noContent(): Response;
        /** Creates a 404 response. */
        notFound(message?: string): Response;
        /** Creates a 405 response and optionally sets the Allow header. */
        methodNotAllowed(methods?: string | string[]): Response;
        /** Reads one cookie value from the request. */
        cookie(request: Request, name: string): string | null;
        /** Reads all cookies from the request into a key/value object. */
        cookie(request: Request): Record<string, string>;
        /** Merges headers into a buffered copy or the original streaming response. */
        withHeaders(response: Response, headers: Record<string, string>): Promise<Response>;
        /** Appends a Set-Cookie header, preserving other cookies. */
        setCookie(response: Response, name: string, value: string, options?: CookieOptions & {
            maxAge?: number;
            expires?: string;
        }): Promise<Response>;
        /** Expires a cookie by appending a Set-Cookie header. */
        clearCookie(response: Response, name: string, options?: CookieOptions): Promise<Response>;
        /** Creates an SSE response pair. */
        sse(): {
            stream: EventStream;
            response: Response;
        };
        /** Return the response from the handler and await writes in an async task. */
        stream(init?: ResponseInit): {
            stream: ResponseStream;
            response: Response;
        };
        /** Creates a small in-process router. */
        router(): Router;
        /** Streams the incoming request and upstream response through the host proxy. */
        proxy(request: PageRequest, target: string): Response;
    }

    /** Global helper collection for common HTTP response patterns. */
    const http: HttpHelpers;

    /** Current page identity. */
    interface PageMeta {
        readonly org: string;
        readonly repo: string;
        /** Decimal Gitea repository ID, or null during local preview. */
        readonly repoId: string | null;
        readonly preview: boolean;
        /** SHA-256 digest of the installed Pages artifact. */
        readonly version: string;
    }

    /** Service shared by all its route mounts. */
    interface PageService {
        readonly name: string;
        /** Registered engine name from the service configuration. */
        readonly runtime: string;
    }

    /** Publication state for this site on the serving instance. */
    interface PageStatus {
        readonly state: "ready" | "updating" | "degraded" | "unavailable";
        /** Artifact currently served on at least one authorized address. */
        readonly version: string | null;
        /** Latest Gitea target, or null in preview. */
        readonly desiredVersion: string | null;
        /** True only for the active release. A draining VM may share its digest. */
        readonly current: boolean;
        /** Addresses currently serving this site. Local preview uses default. */
        readonly published: { readonly default: boolean; readonly custom: boolean };
        /** ISO 8601 timestamp, or null before a successful sync and in preview. */
        readonly lastSuccessfulSync: string | null;
        /** Current publication or reload error code, if any. */
        readonly failure: string | null;
    }

    /** Fixed limits for this service instance. */
    interface PageLimits {
        readonly maxRequestBodyBytes: number;
        readonly maxRequests: number;
        readonly maxStreams: number;
        /** Maximum bytes in one buffered operation. */
        readonly maxBufferBytes: number;
        /** Host data awaiting delivery or I/O. */
        readonly maxInflightBytes: number;
        readonly maxTasks: number;
        /** Subscriptions, event waiters and WebSocket loops. */
        readonly maxLongTasks: number;
    }

    /** Inspect code on errors raised by host operations. */
    interface PageHostError extends Error {
        readonly code: "INVALID_ARGUMENT" | "LIMIT_EXCEEDED" | "BUSY" | "CANCELED" | "TIMEOUT" | "EVENT_OVERFLOW" | "BACKEND_ERROR";
    }

    /** Read-only directory entry from the page source tree. */
    interface PageEntry {
        name: string;
        path: string;
        type: "file" | "dir";
        size: number;
    }

    /** Read-only filesystem view of the current artifact version. */
    interface PageFS {
        /** Lists entries under a page source directory. */
        list(path?: string): PageEntry[];
        /** Reads a source file as bytes. */
        read(path: string): Promise<Uint8Array<ArrayBuffer>>;
        /** Reads a source file as text. */
        readText(path: string): Promise<string>;
        /** Reads a source file as bytes synchronously. */
        readSync(path: string): Uint8Array<ArrayBuffer>;
        /** Reads a source file as text synchronously. */
        readTextSync(path: string): string;
        /** Opens a readable byte stream for a source file. */
        openReadable(path: string, options?: { offset?: number }): ReadableByteStream;
    }

    /** One chunk returned by {@link ReadableByteStream.read}. */
    type ReadableByteStreamReadResult =
        | { done: false; value: Uint8Array<ArrayBuffer> }
        | { done: true; value?: undefined };

    /** Minimal readable byte stream used by page and storage file APIs. */
    interface ReadableByteStream {
        /**
         * Reads the next chunk, up to 1 MiB or the service buffer limit.
         * EOF and I/O errors close the stream automatically.
         */
        read(options?: { size?: number }): Promise<ReadableByteStreamReadResult>;
        /** Cancels and closes the stream. */
        cancel(reason?: string): Promise<void>;
        /** Closes the stream. */
        close(): Promise<void>;
        /** Whether the stream has been closed. */
        readonly closed: boolean;
    }

    interface ResponseStream extends WritableByteStream {
        /** Resolves after the server flushes the response headers. */
        ready(): Promise<void>;
    }

    /** A file or HTTP response writer. */
    interface WritableByteStream {
        /** Writes a text or binary chunk to the stream. */
        write(chunk: string | Uint8Array | ArrayBuffer): Promise<void>;
        /** Flushes buffered output when supported. Rejects after close. */
        flush(): Promise<void>;
        /** Closes the stream. */
        close(): Promise<void>;
        /** Aborts the stream and closes it. */
        abort(reason?: string): Promise<void>;
        /** Whether the stream has been closed. */
        readonly closed: boolean;
    }

    /** Supported text encoding options for storage file reads and writes. */
    type StorageEncoding = "utf8";

    /** Metadata from stat or a directory listing requested with `withFileTypes: true`. */
    interface StorageStat {
        name: string;
        path: string;
        size: number;
        mode: number;
        /** RFC 3339 timestamp with millisecond precision. */
        modTime: string;
        isFile(): boolean;
        isDirectory(): boolean;
    }

    /** Options for storage file reads. */
    interface StorageReadFileOptions {
        encoding?: StorageEncoding;
    }

    /** Options for storage file writes. */
    interface StorageWriteFileOptions {
        encoding?: StorageEncoding;
        mode?: number;
        /** Create the parent directories, including the child namespace if needed. */
        mkdir?: boolean;
        create?: boolean;
        truncate?: boolean;
    }

    /** Options for storage mkdir operations. */
    interface StorageMkdirOptions {
        recursive?: boolean;
        mode?: number;
    }

    /** Options for storage directory listing. */
    interface StorageReaddirOptions {
        /** Include the metadata for each entry in the listing. */
        withFileTypes?: boolean;
        recursive?: boolean;
    }

    /** Options for storage remove operations. */
    interface StorageRmOptions {
        recursive?: boolean;
        force?: boolean;
    }

    /** Repo-scoped read-write storage namespace. */
    interface StorageNamespace {
        /**
         * Opens a relative child namespace. With no arguments, keeps the current
         * namespace. Throws for empty arguments or invalid path segments.
         */
        child(...paths: string[]): StorageNamespace;
        /** Verifies that a path exists. */
        access(path: string): Promise<void>;
        /** Synchronous variant of {@link StorageNamespace.access}. */
        accessSync(path: string): void;
        /** Checks whether a path exists. */
        exists(path: string): Promise<boolean>;
        /** Synchronous variant of {@link StorageNamespace.exists}. */
        existsSync(path: string): boolean;
        /** Reads file metadata. */
        stat(path: string): Promise<StorageStat>;
        /** Synchronous variant of {@link StorageNamespace.stat}. */
        statSync(path: string): StorageStat;
        /** Alias of {@link StorageNamespace.stat}. */
        lstat(path: string): Promise<StorageStat>;
        /** Synchronous alias of {@link StorageNamespace.statSync}. */
        lstatSync(path: string): StorageStat;
        /** Lists entries under a directory. */
        readdir(path: string | undefined, options: StorageReaddirOptions & { withFileTypes: true }): Promise<StorageStat[]>;
        readdir(path?: string, options?: StorageReaddirOptions & { withFileTypes?: false }): Promise<string[]>;
        readdir(path?: string, options?: StorageReaddirOptions): Promise<string[] | StorageStat[]>;
        /** Synchronous variant of {@link StorageNamespace.readdir}. */
        readdirSync(path: string | undefined, options: StorageReaddirOptions & { withFileTypes: true }): StorageStat[];
        readdirSync(path?: string, options?: StorageReaddirOptions & { withFileTypes?: false }): string[];
        readdirSync(path?: string, options?: StorageReaddirOptions): string[] | StorageStat[];
        /** Opens a file for streaming reads. */
        openReadable(path: string, options?: { offset?: number }): ReadableByteStream;
        /** Opens a file for streaming writes. */
        openWritable(path: string, options?: Omit<StorageWriteFileOptions, "encoding">): WritableByteStream;
        /** Reads a full file into memory. */
        readFile(path: string, options?: { encoding?: undefined }): Promise<Uint8Array<ArrayBuffer>>;
        readFile(path: string, options: StorageEncoding | { encoding: StorageEncoding }): Promise<string>;
        readFile(path: string, options?: StorageReadFileOptions | StorageEncoding): Promise<Uint8Array<ArrayBuffer> | string>;
        /** Synchronous variant of {@link StorageNamespace.readFile}. */
        readFileSync(path: string, options?: { encoding?: undefined }): Uint8Array<ArrayBuffer>;
        readFileSync(path: string, options: StorageEncoding | { encoding: StorageEncoding }): string;
        readFileSync(path: string, options?: StorageReadFileOptions | StorageEncoding): Uint8Array<ArrayBuffer> | string;
        /** Writes a full file from memory. */
        writeFile(path: string, data: string | Uint8Array | ArrayBuffer, options?: StorageWriteFileOptions): Promise<void>;
        /** Synchronous variant of {@link StorageNamespace.writeFile}. */
        writeFileSync(path: string, data: string | Uint8Array | ArrayBuffer, options?: StorageWriteFileOptions): void;
        /** Creates a directory. */
        mkdir(path: string, options?: StorageMkdirOptions): Promise<void>;
        /** Synchronous variant of {@link StorageNamespace.mkdir}. */
        mkdirSync(path: string, options?: StorageMkdirOptions): void;
        /** Removes a file or directory. */
        rm(path: string, options?: StorageRmOptions): Promise<void>;
        /** Synchronous variant of {@link StorageNamespace.rm}. */
        rmSync(path: string, options?: StorageRmOptions): void;
        /** Removes one file path. */
        unlink(path: string): Promise<void>;
        /** Synchronous variant of {@link StorageNamespace.unlink}. */
        unlinkSync(path: string): void;
        /** Renames or moves a file path. */
        rename(oldPath: string, newPath: string): Promise<void>;
        /** Synchronous variant of {@link StorageNamespace.rename}. */
        renameSync(oldPath: string, newPath: string): void;
        /**
         * Copies a file and rejects on destination commit failure.
         * Identical normalized paths preserve the existing file.
         */
        copyFile(src: string, dest: string): Promise<void>;
        /** Synchronous variant of {@link StorageNamespace.copyFile}. Throws on commit failure. */
        copyFileSync(src: string, dest: string): void;
    }

    /** Result of one KV list page. */
    interface KVListResult {
        keys: string[];
        items: { key: string; value: string }[];
        cursor: string;
        hasNext: boolean;
    }

    /** Simple string KV operations scoped by namespace. */
    interface KVOps {
        get(key: string): string | null;
        set(key: string, value: string, ttlMs?: number): void;
        delete(key: string): boolean;
        putIfNotExists(key: string, value: string, ttlMs?: number): boolean;
        compareAndSwap(key: string, oldValue: string, newValue: string): boolean;
        list(limit?: number, cursor?: string): KVListResult;
    }

    /** Access to org-scoped and repo-scoped KV namespaces. */
    interface KVSystem {
        /** Opens a repo namespace. Requires at least one valid relative group path. */
        repo(group: string, ...children: string[]): KVOps;
        /** Opens an org namespace. Requires at least one valid relative group path. */
        org(group: string, ...children: string[]): KVOps;
    }

    /** Broadcast event system backed by the server event bus. */
    interface EventSystem {
        /**
         * Waits for the next broadcast event on the given key.
         *
         * Local overflow rejects with an Error after queued messages are read.
         * The next call establishes a fresh subscription.
         */
        load(key: string): Promise<string>;
        /** Broadcasts one event value to the given key. */
        put(key: string, value: string): Promise<void>;
    }

    /** Host metadata exposed to page scripts. */
    interface PageHost {
        readonly meta: PageMeta;
        readonly service: PageService;
        /** Read a fresh immutable snapshot from local memory. */
        status(): PageStatus;
        /** Runs once per live instance. Timers, pending host calls and event waits keep this scope alive. */
        onActivate(callback: (signal: AbortSignal) => void | Promise<void>): void;
        readonly limits: PageLimits;
    }

    /** Service metadata, limits, and lifecycle. */
    const page: PageHost;
    /** Read-only page source files from the current artifact. */
    const fs: PageFS;
    /** Read-write repo-scoped storage isolated to the current repo. */
    const storage: StorageNamespace;
    /** String KV stores scoped to the current org or repo. */
    const kv: KVSystem;
    /** Broadcast events shared across page versions in the same repo. */
    const event: EventSystem;
    /** Broadcast events scoped to the current artifact version. */
    const versionEvent: EventSystem;

    interface PageWebSocketEvents {
        open: object;
        close: object;
        error: { error: string };
        message: { data: string | Uint8Array<ArrayBuffer> };
    }

    /** Server-side socket returned by {@link upgradeWebSocket}. */
    interface PageWebSocket {
        readonly CONNECTING: 0;
        readonly OPEN: 1;
        readonly CLOSING: 2;
        readonly CLOSED: 3;
        readonly readyState: number;
        onopen: ((event: object) => void) | null;
        onclose: ((event: object) => void) | null;
        onerror: ((event: PageWebSocketEvents["error"]) => void) | null;
        onmessage: ((event: PageWebSocketEvents["message"]) => void) | null;
        addEventListener<K extends keyof PageWebSocketEvents>(type: K, listener: (event: PageWebSocketEvents[K]) => void): void;
        /** Requires an open socket. Sends up to 1 MiB from the visible byte range. */
        send(data: string | Uint8Array | ArrayBuffer): Promise<void>;
        /** Closes the connection. Invalid server close codes throw a TypeError. */
        close(code?: number): void;
    }

    /** Upgrades the current request to a WebSocket response pair. */
    function upgradeWebSocket(request?: PageRequest): {
        socket: PageWebSocket;
        response: Response;
    };

    /** Server-sent event writer returned by {@link http.sse}. */
    interface EventStream {
        /** Encodes one SSE event and writes it to the stream. */
        send(data: string, options?: {
            event?: string;
            id?: string;
            retry?: number;
        }): Promise<void>;
        /** Closes the SSE stream. */
        close(): void;
        /** Whether the SSE stream has been closed. */
        readonly closed: boolean;
    }
}

export {};
