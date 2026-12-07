//! Rust backend: Axum + tokio + redis crate. Implements contract/openapi.yaml.

use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::Duration;

use axum::{
    body::Bytes,
    extract::{rejection::BytesRejection, DefaultBodyLimit, Path, State},
    http::{HeaderName, HeaderValue, StatusCode},
    response::{IntoResponse, Response},
    routing::{get, post},
    Json, Router,
};
use redis::aio::MultiplexedConnection;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

#[global_allocator]
static GLOBAL: mimalloc::MiMalloc = mimalloc::MiMalloc;

const MAX_BODY_BYTES: usize = 64 * 1024;
const COUNT_KEY: &str = "items:count";
const OP_TIMEOUT: Duration = Duration::from_secs(5);
static X_DATA_SOURCE: HeaderName = HeaderName::from_static("x-data-source");

/// One multiplexed connection per worker thread (AGENTS.md §7 rule 4), used round-robin.
struct AppState {
    conns: Vec<MultiplexedConnection>,
    next: AtomicUsize,
}

impl AppState {
    fn conn(&self) -> MultiplexedConnection {
        let i = self.next.fetch_add(1, Ordering::Relaxed) % self.conns.len();
        self.conns[i].clone()
    }
}

#[derive(Deserialize)]
struct CreateRequest {
    data: Option<Value>,
}

#[derive(Serialize, Deserialize)]
struct StoredItem {
    id: String,
    data: Value,
    created_at: String,
}

#[derive(Serialize)]
struct ItemResponse {
    id: String,
    data: Value,
    created_at: String,
    source: &'static str,
}

fn err(status: StatusCode, msg: &str) -> Response {
    (status, Json(json!({ "error": msg }))).into_response()
}

fn now_rfc3339() -> String {
    time::OffsetDateTime::now_utc()
        .format(&time::format_description::well_known::Rfc3339)
        .unwrap_or_default()
}

fn valid_uuid(s: &str) -> bool {
    let b = s.as_bytes();
    if b.len() != 36 {
        return false;
    }
    b.iter().enumerate().all(|(i, c)| match i {
        8 | 13 | 18 | 23 => *c == b'-',
        _ => c.is_ascii_hexdigit(),
    })
}

async fn health(State(st): State<Arc<AppState>>) -> Response {
    let mut c = st.conn();
    match redis::cmd("PING").query_async::<String>(&mut c).await {
        Ok(_) => (StatusCode::OK, Json(json!({ "status": "ok" }))).into_response(),
        Err(_) => err(StatusCode::SERVICE_UNAVAILABLE, "valkey unavailable"),
    }
}

async fn create_item(
    State(st): State<Arc<AppState>>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let body = match body {
        Ok(b) => b,
        Err(r) if r.status() == StatusCode::PAYLOAD_TOO_LARGE => {
            return err(StatusCode::PAYLOAD_TOO_LARGE, "body too large")
        }
        Err(_) => return err(StatusCode::BAD_REQUEST, "invalid body"),
    };
    let req: CreateRequest = match serde_json::from_slice(&body) {
        Ok(r) => r,
        Err(_) => return err(StatusCode::BAD_REQUEST, "invalid JSON"),
    };
    let data = match req.data {
        Some(d) if !d.is_null() => d,
        _ => return err(StatusCode::BAD_REQUEST, "missing data"),
    };
    let id = uuid::Uuid::new_v4().to_string();
    let doc = match serde_json::to_string(&StoredItem { id: id.clone(), data, created_at: now_rfc3339() }) {
        Ok(d) => d,
        Err(_) => return err(StatusCode::BAD_REQUEST, "invalid data"),
    };
    let mut c = st.conn();
    let res = redis::pipe()
        .atomic()
        .cmd("SET")
        .arg(format!("item:{id}"))
        .arg(doc)
        .ignore()
        .cmd("INCR")
        .arg(COUNT_KEY)
        .query_async::<(i64,)>(&mut c)
        .await;
    match res {
        Ok((count,)) => (StatusCode::CREATED, Json(json!({ "id": id, "count": count }))).into_response(),
        Err(_) => err(StatusCode::SERVICE_UNAVAILABLE, "valkey error"),
    }
}

async fn count_items(State(st): State<Arc<AppState>>) -> Response {
    let mut c = st.conn();
    match redis::cmd("GET").arg(COUNT_KEY).query_async::<Option<i64>>(&mut c).await {
        Ok(n) => (StatusCode::OK, Json(json!({ "count": n.unwrap_or(0) }))).into_response(),
        Err(_) => err(StatusCode::SERVICE_UNAVAILABLE, "valkey error"),
    }
}

async fn get_item(State(st): State<Arc<AppState>>, Path(id): Path<String>) -> Response {
    if !valid_uuid(&id) {
        return err(StatusCode::BAD_REQUEST, "malformed id");
    }
    let mut c = st.conn();
    let raw = match redis::cmd("GET")
        .arg(format!("item:{id}"))
        .query_async::<Option<String>>(&mut c)
        .await
    {
        Ok(v) => v,
        Err(_) => return err(StatusCode::SERVICE_UNAVAILABLE, "valkey error"),
    };
    let (body, source) = match raw {
        // Miss: mock built for this request. Never on error.
        None => (
            ItemResponse { id, data: json!({ "mock": true }), created_at: now_rfc3339(), source: "mock" },
            "mock",
        ),
        Some(raw) => match serde_json::from_str::<StoredItem>(&raw) {
            Ok(it) => (
                ItemResponse { id: it.id, data: it.data, created_at: it.created_at, source: "db" },
                "db",
            ),
            Err(_) => return err(StatusCode::SERVICE_UNAVAILABLE, "corrupt item"),
        },
    };
    let mut resp = (StatusCode::OK, Json(body)).into_response();
    resp.headers_mut().insert(X_DATA_SOURCE.clone(), HeaderValue::from_static(source));
    resp
}

fn main() {
    let port = std::env::var("PORT").unwrap_or_else(|_| "8080".into());
    let addr = std::env::var("VALKEY_ADDR").unwrap_or_else(|_| "127.0.0.1:6379".into());
    let multi = std::env::var("BENCH_MODE").as_deref() == Ok("multi");
    let threads: usize = if multi {
        std::env::var("BENCH_THREADS").ok().and_then(|v| v.parse().ok()).filter(|n| *n > 0).unwrap_or(1)
    } else {
        1
    };

    let rt = if multi {
        tokio::runtime::Builder::new_multi_thread().worker_threads(threads).enable_all().build()
    } else {
        tokio::runtime::Builder::new_current_thread().enable_all().build()
    }
    .expect("tokio runtime");

    rt.block_on(async move {
        let client = redis::Client::open(format!("redis://{addr}/")).expect("valkey url");
        let mut conns = Vec::with_capacity(threads);
        for _ in 0..threads {
            let mut c = client.get_multiplexed_async_connection().await.expect("valkey connect");
            c.set_response_timeout(OP_TIMEOUT);
            conns.push(c);
        }
        let state = Arc::new(AppState { conns, next: AtomicUsize::new(0) });

        let app = Router::new()
            .route("/health", get(health))
            .route("/items", post(create_item))
            .route("/items/count", get(count_items))
            .route("/items/{id}", get(get_item))
            .layer(DefaultBodyLimit::max(MAX_BODY_BYTES))
            .with_state(state);

        let listener = tokio::net::TcpListener::bind(format!("0.0.0.0:{port}")).await.expect("bind");
        eprintln!("rust backend listening on :{port} mode={} threads={threads}", if multi { "multi" } else { "single" });
        axum::serve(listener, app).await.expect("serve");
    });
}
