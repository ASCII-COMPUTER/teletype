//! The node on this computer: where its local API is, what it says about itself, a
//! pairing code from it, and starting one. The local API is loopback-only and trusted,
//! so asking it for a pairing code is how the desktop app pairs with its own computer.

use std::path::{Path, PathBuf};
use std::time::Duration;

use serde::Serialize;
use serde_json::Value;

/// The node's default local API address (config.DefaultListen in the runtime).
pub const DEFAULT_LISTEN: &str = "127.0.0.1:7340";

#[derive(Debug, Clone, Default, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct LocalNode {
    pub running: bool,
    pub api: String,
    pub node_id: String,
    pub name: String,
    /// Why it isn't reachable, when it isn't.
    pub error: String,
}

/// Looks up an environment variable; tests pass their own.
pub type Env<'a> = &'a dyn Fn(&str) -> Option<String>;

pub fn os_env(key: &str) -> Option<String> {
    std::env::var(key).ok().filter(|v| !v.is_empty())
}

/// The node's data directory, as the runtime picks it (config.DefaultDataDir).
pub fn data_dir(env: Env, os: &str, home: Option<PathBuf>) -> Option<PathBuf> {
    if let Some(d) = env("TELETYPE_DATA_DIR") {
        return Some(PathBuf::from(d));
    }
    match os {
        "windows" => {
            if let Some(d) = env("LOCALAPPDATA") {
                return Some(Path::new(&d).join("teletype"));
            }
        }
        "macos" => return home.map(|h| h.join("Library").join("Application Support").join("teletype")),
        _ => {}
    }
    if let Some(d) = env("XDG_DATA_HOME") {
        return Some(Path::new(&d).join("teletype"));
    }
    home.map(|h| h.join(".local").join("share").join("teletype"))
}

/// A base URL to reach a listen address from this computer: a wildcard host means
/// loopback.
pub fn listen_to_base(listen: &str) -> String {
    let (host, port) = match listen.rsplit_once(':') {
        Some((h, p)) => (h, p),
        None => return format!("http://{listen}"),
    };
    let host = match host {
        "" | "0.0.0.0" => "127.0.0.1",
        "[::]" | "::" => "[::1]",
        h => h,
    };
    format!("http://{host}:{port}")
}

/// The local API's base URL: $TELETYPE_ADDR (as the CLI uses it), else the `listen`
/// address in the node's config.json, else the default.
pub fn api_base(env: Env, config_json: Option<&str>) -> String {
    if let Some(a) = env("TELETYPE_ADDR") {
        return a.trim_end_matches('/').to_string();
    }
    let listen = config_json
        .and_then(|c| serde_json::from_str::<Value>(c).ok())
        .and_then(|v| v.get("listen").and_then(Value::as_str).map(str::to_string))
        .filter(|l| !l.is_empty());
    listen_to_base(listen.as_deref().unwrap_or(DEFAULT_LISTEN))
}

/// The API base for this computer's node, from the real environment.
pub fn local_api_base() -> String {
    let os = std::env::consts::OS;
    let home = home_dir();
    let config = data_dir(&os_env, os, home)
        .and_then(|d| std::fs::read_to_string(d.join("config.json")).ok());
    api_base(&os_env, config.as_deref())
}

fn home_dir() -> Option<PathBuf> {
    os_env("HOME").or_else(|| os_env("USERPROFILE")).map(PathBuf::from)
}

/// Calls a Connect unary method with JSON. Errors carry the server's message.
pub fn call(base: &str, method: &str, body: &str, timeout: Duration) -> Result<Value, String> {
    let agent: ureq::Agent = ureq::Agent::config_builder()
        .timeout_global(Some(timeout))
        .http_status_as_error(false)
        .proxy(None)
        .build()
        .into();
    let url = format!("{}/{}", base.trim_end_matches('/'), method);
    let mut res = agent
        .post(&url)
        .header("Content-Type", "application/json")
        .send(body)
        .map_err(|e| e.to_string())?;
    let status = res.status();
    let text = res.body_mut().read_to_string().map_err(|e| e.to_string())?;
    if !status.is_success() {
        return Err(connect_error(status.as_u16(), &text));
    }
    serde_json::from_str(&text).map_err(|e| format!("bad response from the node: {e}"))
}

/// The message in a Connect error body, e.g. {"code":"not_found","message":"..."}.
pub fn connect_error(status: u16, body: &str) -> String {
    let v: Option<Value> = serde_json::from_str(body).ok();
    let field = |k: &str| v.as_ref().and_then(|v| v.get(k)).and_then(Value::as_str).filter(|s| !s.is_empty());
    match (field("message"), field("code")) {
        (Some(m), _) => m.to_string(),
        (None, Some(c)) => c.to_string(),
        _ => format!("HTTP {status}"),
    }
}

/// Asks the node at base about itself.
pub fn probe(base: &str) -> LocalNode {
    let mut n = LocalNode { api: base.to_string(), ..Default::default() };
    match call(base, "teletype.v1.NodeService/GetNodeInfo", "{}", Duration::from_secs(2)) {
        Ok(v) => {
            let node = v.get("node");
            let s = |k: &str| node.and_then(|n| n.get(k)).and_then(Value::as_str).unwrap_or("").to_string();
            n.node_id = s("nodeId");
            n.name = s("name");
            n.running = !n.node_id.is_empty();
            if !n.running {
                n.error = "the node didn't say who it is".into();
            }
        }
        Err(e) => n.error = e,
    }
    n
}

/// A single-use pairing code from the node at base.
pub fn pairing_code(base: &str) -> Result<String, String> {
    let v = call(base, "teletype.v1.SurfaceService/CreatePairing", "{}", Duration::from_secs(10))?;
    v.get("code")
        .and_then(Value::as_str)
        .filter(|c| !c.is_empty())
        .map(str::to_string)
        .ok_or_else(|| "the node returned no pairing code".into())
}

/// The `teletype` binary to start: $TELETYPE_BIN, else one beside this app, else
/// whatever PATH finds.
pub fn find_binary(env: Env, exe_dir: Option<&Path>, exists: &dyn Fn(&Path) -> bool) -> PathBuf {
    if let Some(b) = env("TELETYPE_BIN") {
        return PathBuf::from(b);
    }
    let name = if cfg!(windows) { "teletype.exe" } else { "teletype" };
    if let Some(dir) = exe_dir {
        let p = dir.join(name);
        if exists(&p) {
            return p;
        }
    }
    PathBuf::from(name)
}

/// Starts `teletype daemon` in the background, its output in log. It outlives the app.
pub fn start(log: &Path) -> Result<(), String> {
    use std::process::{Command, Stdio};

    let exe_dir = std::env::current_exe().ok().and_then(|p| p.parent().map(Path::to_path_buf));
    let bin = find_binary(&os_env, exe_dir.as_deref(), &|p| p.is_file());
    if let Some(dir) = log.parent() {
        std::fs::create_dir_all(dir).map_err(|e| format!("can't create {}: {e}", dir.display()))?;
    }
    let out = std::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(log)
        .map_err(|e| format!("can't open {}: {e}", log.display()))?;
    let err = out.try_clone().map_err(|e| e.to_string())?;

    let mut cmd = Command::new(&bin);
    cmd.arg("daemon").stdin(Stdio::null()).stdout(out).stderr(err);
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        const CREATE_NO_WINDOW: u32 = 0x0800_0000;
        const CREATE_NEW_PROCESS_GROUP: u32 = 0x0000_0200;
        cmd.creation_flags(CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP);
    }
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        cmd.process_group(0);
    }
    let mut child = cmd.spawn().map_err(|e| {
        if e.kind() == std::io::ErrorKind::NotFound {
            format!("can't find {}; install TELETYPE or set TELETYPE_BIN", bin.display())
        } else {
            format!("can't start {}: {e}", bin.display())
        }
    })?;
    // Reap it if it exits while the app runs.
    std::thread::spawn(move || {
        let _ = child.wait();
    });
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;
    use std::io::{BufRead, BufReader, Read, Write};
    use std::net::TcpListener;

    fn env_of(pairs: &[(&str, &str)]) -> impl Fn(&str) -> Option<String> {
        let m: HashMap<String, String> = pairs.iter().map(|(k, v)| (k.to_string(), v.to_string())).collect();
        move |k| m.get(k).cloned()
    }

    #[test]
    fn data_dir_follows_the_runtime() {
        let home = Some(PathBuf::from("/home/u"));
        let e = env_of(&[("TELETYPE_DATA_DIR", "/data")]);
        assert_eq!(data_dir(&e, "linux", home.clone()), Some(PathBuf::from("/data")));
        let e = env_of(&[("LOCALAPPDATA", "C:/Users/u/AppData/Local")]);
        assert_eq!(data_dir(&e, "windows", None), Some(Path::new("C:/Users/u/AppData/Local").join("teletype")));
        let e = env_of(&[]);
        assert_eq!(
            data_dir(&e, "macos", home.clone()),
            Some(PathBuf::from("/home/u").join("Library").join("Application Support").join("teletype"))
        );
        let e = env_of(&[("XDG_DATA_HOME", "/xdg")]);
        assert_eq!(data_dir(&e, "linux", home.clone()), Some(Path::new("/xdg").join("teletype")));
        let e = env_of(&[]);
        assert_eq!(
            data_dir(&e, "linux", home),
            Some(PathBuf::from("/home/u").join(".local").join("share").join("teletype"))
        );
        assert_eq!(data_dir(&e, "linux", None), None);
    }

    #[test]
    fn listen_addresses_become_urls() {
        assert_eq!(listen_to_base("127.0.0.1:7340"), "http://127.0.0.1:7340");
        assert_eq!(listen_to_base("0.0.0.0:9000"), "http://127.0.0.1:9000");
        assert_eq!(listen_to_base(":9000"), "http://127.0.0.1:9000");
        assert_eq!(listen_to_base("[::]:9000"), "http://[::1]:9000");
        assert_eq!(listen_to_base("localhost:9000"), "http://localhost:9000");
    }

    #[test]
    fn api_base_prefers_env_then_config() {
        let e = env_of(&[("TELETYPE_ADDR", "http://10.0.0.5:7340/")]);
        assert_eq!(api_base(&e, Some(r#"{"listen":"127.0.0.1:1"}"#)), "http://10.0.0.5:7340");
        let e = env_of(&[]);
        assert_eq!(api_base(&e, Some(r#"{"listen":"0.0.0.0:7400"}"#)), "http://127.0.0.1:7400");
        assert_eq!(api_base(&e, Some(r#"{"listen":""}"#)), "http://127.0.0.1:7340");
        assert_eq!(api_base(&e, Some("not json")), "http://127.0.0.1:7340");
        assert_eq!(api_base(&e, None), "http://127.0.0.1:7340");
    }

    #[test]
    fn connect_errors_read_the_message() {
        assert_eq!(connect_error(404, r#"{"code":"not_found","message":"no such thing"}"#), "no such thing");
        assert_eq!(connect_error(403, r#"{"code":"permission_denied"}"#), "permission_denied");
        assert_eq!(connect_error(502, "<html>"), "HTTP 502");
    }

    #[test]
    fn binary_lookup() {
        let e = env_of(&[("TELETYPE_BIN", "/opt/teletype")]);
        assert_eq!(find_binary(&e, Some(Path::new("/app")), &|_| true), PathBuf::from("/opt/teletype"));
        let e = env_of(&[]);
        let name = if cfg!(windows) { "teletype.exe" } else { "teletype" };
        assert_eq!(find_binary(&e, Some(Path::new("/app")), &|_| true), Path::new("/app").join(name));
        assert_eq!(find_binary(&e, Some(Path::new("/app")), &|_| false), PathBuf::from(name));
        assert_eq!(find_binary(&e, None, &|_| true), PathBuf::from(name));
    }

    /// A small HTTP server: answers the requests in turn with the replies (404 if the
    /// path isn't the expected one) and hands back what it was sent.
    fn fake_node(replies: Vec<(&'static str, u16, &'static str)>) -> (String, std::thread::JoinHandle<Vec<(String, String)>>) {
        let l = TcpListener::bind("127.0.0.1:0").unwrap();
        let base = format!("http://{}", l.local_addr().unwrap());
        let h = std::thread::spawn(move || {
            let mut seen = Vec::new();
            for &(want, status, reply) in &replies {
                let (mut s, _) = l.accept().unwrap();
                let mut r = BufReader::new(s.try_clone().unwrap());
                let mut line = String::new();
                r.read_line(&mut line).unwrap();
                let path = line.split_whitespace().nth(1).unwrap_or("").to_string();
                let mut len = 0usize;
                let mut ctype = String::new();
                loop {
                    let mut h = String::new();
                    r.read_line(&mut h).unwrap();
                    let h = h.trim_end();
                    if h.is_empty() {
                        break;
                    }
                    let (k, v) = h.split_once(':').unwrap();
                    match k.to_ascii_lowercase().as_str() {
                        "content-length" => len = v.trim().parse().unwrap(),
                        "content-type" => ctype = v.trim().to_string(),
                        _ => {}
                    }
                }
                let mut body = vec![0; len];
                r.read_exact(&mut body).unwrap();
                assert_eq!(ctype, "application/json");
                let (status, reply) = if path == want { (status, reply) } else { (404, "{}") };
                write!(
                    s,
                    "HTTP/1.1 {status} X\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{reply}",
                    reply.len()
                )
                .unwrap();
                seen.push((path, String::from_utf8(body).unwrap()));
            }
            seen
        });
        (base, h)
    }

    #[test]
    fn probes_a_running_node() {
        let (base, h) = fake_node(vec![(
            "/teletype.v1.NodeService/GetNodeInfo",
            200,
            r#"{"node":{"nodeId":"tt1abc","name":"workstation","version":"dev"}}"#,
        )]);
        let n = probe(&base);
        assert_eq!(
            n,
            LocalNode { running: true, api: base.clone(), node_id: "tt1abc".into(), name: "workstation".into(), error: "".into() }
        );
        assert_eq!(h.join().unwrap(), vec![("/teletype.v1.NodeService/GetNodeInfo".to_string(), "{}".to_string())]);
    }

    #[test]
    fn probe_reports_no_node() {
        // Nothing listens on a port we just freed.
        let base = {
            let l = TcpListener::bind("127.0.0.1:0").unwrap();
            format!("http://{}", l.local_addr().unwrap())
        };
        let n = probe(&base);
        assert!(!n.running);
        assert!(!n.error.is_empty());
    }

    #[test]
    fn gets_a_pairing_code() {
        let (base, h) = fake_node(vec![
            ("/teletype.v1.SurfaceService/CreatePairing", 200, r#"{"code":"tt-pair-xyz","expiresAt":"2026-12-03T00:00:00Z"}"#),
            ("/teletype.v1.SurfaceService/CreatePairing", 403, r#"{"code":"permission_denied","message":"only the local API may pair"}"#),
        ]);
        assert_eq!(pairing_code(&base), Ok("tt-pair-xyz".to_string()));
        assert_eq!(pairing_code(&base), Err("only the local API may pair".to_string()));
        h.join().unwrap();
    }

    #[test]
    fn start_reports_a_missing_binary() {
        // SAFETY: tests in this module don't read TELETYPE_BIN concurrently except this one.
        unsafe { std::env::set_var("TELETYPE_BIN", "/definitely/not/here/teletype") };
        let log = std::env::temp_dir().join("teletype-desktop-test").join("node.log");
        let err = start(&log).unwrap_err();
        unsafe { std::env::remove_var("TELETYPE_BIN") };
        assert!(err.contains("can't find"), "{err}");
    }
}
