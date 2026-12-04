//! TELETYPE desktop: the web UI as a surface. It pairs with the network like the phone
//! app does and reaches nodes over the surface link; this side keeps the device key in
//! the system keychain, finds (or starts) the node on this computer, notifies, and
//! lives in the tray.

pub mod node;

use serde::Serialize;
use tauri::menu::{Menu, MenuItem};
use tauri::tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent};
use tauri::{AppHandle, Manager, WindowEvent};

/// The keychain service the app's secrets are kept under.
const KEYCHAIN_SERVICE: &str = "computer.ascii.teletype";

/// Secrets the web UI may keep: short names, so it can't wander the keychain.
fn valid_key(key: &str) -> bool {
    !key.is_empty() && key.len() <= 64 && key.bytes().all(|b| b.is_ascii_alphanumeric() || b"._-".contains(&b))
}

fn entry(key: &str) -> Result<keyring::Entry, String> {
    if !valid_key(key) {
        return Err(format!("invalid secret name {key:?}"));
    }
    keyring::Entry::new(KEYCHAIN_SERVICE, key).map_err(|e| e.to_string())
}

#[tauri::command]
fn secret_get(key: String) -> Result<Option<String>, String> {
    match entry(&key)?.get_password() {
        Ok(v) => Ok(Some(v)),
        Err(keyring::Error::NoEntry) => Ok(None),
        Err(e) => Err(e.to_string()),
    }
}

#[tauri::command]
fn secret_set(key: String, value: String) -> Result<(), String> {
    entry(&key)?.set_password(&value).map_err(|e| e.to_string())
}

#[tauri::command]
fn secret_delete(key: String) -> Result<(), String> {
    match entry(&key)?.delete_credential() {
        Ok(()) | Err(keyring::Error::NoEntry) => Ok(()),
        Err(e) => Err(e.to_string()),
    }
}

#[derive(Serialize)]
struct DeviceInfo {
    name: String,
    platform: String,
}

/// The surface platform name for an OS, as the nodes list it.
fn platform_name(os: &str) -> &str {
    match os {
        "macos" | "windows" | "linux" => os,
        _ => "desktop",
    }
}

fn computer_name() -> String {
    let from_env = node::os_env("COMPUTERNAME").or_else(|| node::os_env("HOSTNAME"));
    let from_cmd = || {
        let cmd = if cfg!(target_os = "macos") { ("scutil", vec!["--get", "ComputerName"]) } else { ("hostname", vec![]) };
        std::process::Command::new(cmd.0)
            .args(cmd.1)
            .output()
            .ok()
            .filter(|o| o.status.success())
            .map(|o| String::from_utf8_lossy(&o.stdout).trim().to_string())
            .filter(|s| !s.is_empty())
    };
    from_env.or_else(from_cmd).unwrap_or_else(|| "Desktop".into())
}

#[tauri::command]
fn device_info() -> DeviceInfo {
    DeviceInfo { name: computer_name(), platform: platform_name(std::env::consts::OS).into() }
}

#[tauri::command]
async fn local_node() -> Result<node::LocalNode, String> {
    tauri::async_runtime::spawn_blocking(|| node::probe(&node::local_api_base()))
        .await
        .map_err(|e| e.to_string())
}

#[tauri::command]
async fn local_pairing_code() -> Result<String, String> {
    tauri::async_runtime::spawn_blocking(|| node::pairing_code(&node::local_api_base()))
        .await
        .map_err(|e| e.to_string())?
}

#[tauri::command]
fn start_node(app: AppHandle) -> Result<(), String> {
    let dir = app.path().app_log_dir().map_err(|e| e.to_string())?;
    node::start(&dir.join("node.log"))
}

fn show_main(app: &AppHandle) {
    if let Some(w) = app.get_webview_window("main") {
        let _ = w.show();
        let _ = w.unminimize();
        let _ = w.set_focus();
    }
}

pub fn run() {
    tauri::Builder::default()
        // First, so a second launch hands over before anything else starts.
        .plugin(tauri_plugin_single_instance::init(|app, _args, _cwd| show_main(app)))
        .plugin(tauri_plugin_notification::init())
        .plugin(tauri_plugin_opener::init())
        .invoke_handler(tauri::generate_handler![
            secret_get,
            secret_set,
            secret_delete,
            device_info,
            local_node,
            local_pairing_code,
            start_node,
        ])
        .setup(|app| {
            let open = MenuItem::with_id(app, "open", "Open TELETYPE", true, None::<&str>)?;
            let quit = MenuItem::with_id(app, "quit", "Quit", true, None::<&str>)?;
            let menu = Menu::with_items(app, &[&open, &quit])?;
            let mut tray = TrayIconBuilder::with_id("main")
                .tooltip("TELETYPE")
                .menu(&menu)
                .show_menu_on_left_click(false)
                .on_menu_event(|app, ev| match ev.id.as_ref() {
                    "open" => show_main(app),
                    "quit" => app.exit(0),
                    _ => {}
                })
                .on_tray_icon_event(|tray, ev| {
                    if let TrayIconEvent::Click { button: MouseButton::Left, button_state: MouseButtonState::Up, .. } = ev {
                        show_main(tray.app_handle());
                    }
                });
            if let Some(icon) = app.default_window_icon() {
                tray = tray.icon(icon.clone());
            }
            tray.build(app)?;
            Ok(())
        })
        // Closing the window keeps the app in the tray, so approvals still notify.
        .on_window_event(|window, ev| {
            if let WindowEvent::CloseRequested { api, .. } = ev
                && window.label() == "main"
            {
                api.prevent_close();
                let _ = window.hide();
            }
        })
        .run(tauri::generate_context!())
        .expect("error while running TELETYPE");
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn secret_names() {
        assert!(valid_key("seed"));
        assert!(valid_key("node.tt1abc_2-x"));
        assert!(!valid_key(""));
        assert!(!valid_key("a/b"));
        assert!(!valid_key("a b"));
        assert!(!valid_key(&"x".repeat(65)));
    }

    #[test]
    fn platforms() {
        assert_eq!(platform_name("windows"), "windows");
        assert_eq!(platform_name("macos"), "macos");
        assert_eq!(platform_name("linux"), "linux");
        assert_eq!(platform_name("freebsd"), "desktop");
    }
}

/// Writes, reads and deletes a throwaway entry in the real keychain. Run by hand:
/// cargo test -- --ignored keychain
#[cfg(test)]
mod keychain_tests {
    #[test]
    #[ignore]
    fn keychain_round_trip() {
        let key = "test.round-trip";
        super::secret_delete(key.into()).unwrap();
        assert_eq!(super::secret_get(key.into()).unwrap(), None);
        super::secret_set(key.into(), "0123abcd".into()).unwrap();
        assert_eq!(super::secret_get(key.into()).unwrap().as_deref(), Some("0123abcd"));
        super::secret_delete(key.into()).unwrap();
        assert_eq!(super::secret_get(key.into()).unwrap(), None);
    }
}
