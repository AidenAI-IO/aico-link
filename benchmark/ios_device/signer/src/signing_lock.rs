//! Serialize keyring identity/profile creation for one Apple account across phones.
use rootcause::prelude::*;
use sha2::{Digest, Sha256};
use std::{
    fs::{File, OpenOptions},
    path::Path,
};

pub fn acquire(email: &str) -> Result<File, Report> {
    let home = if cfg!(windows) {
        std::env::var_os("LOCALAPPDATA").or_else(|| std::env::var_os("USERPROFILE"))
    } else {
        std::env::var_os("HOME")
    }
    .ok_or_else(|| report!("Cannot locate the local signing lock directory"))?;
    acquire_at(
        &std::path::PathBuf::from(home).join(".cache/aico-ios/locks"),
        email,
    )
}

fn acquire_at(directory: &Path, email: &str) -> Result<File, Report> {
    std::fs::create_dir_all(directory)?;
    let digest = format!(
        "{:x}",
        Sha256::digest(email.trim().to_lowercase().as_bytes())
    );
    let file = OpenOptions::new()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .open(directory.join(format!("signing-{digest}")))?;
    file.try_lock().context("Another setup is preparing this Apple ID's signing identity. Finish it and retry; no certificates were revoked.")?;
    Ok(file) // The OS releases the lock on close, including after process termination.
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn account_lock_serializes_processes_and_releases_on_close() {
        if let Some(directory) = std::env::var_os("AICO_SIGNING_LOCK_TEST_DIR") {
            let expected = std::env::var("AICO_SIGNING_LOCK_TEST_AVAILABLE").unwrap() == "yes";
            assert_eq!(
                acquire_at(Path::new(&directory), "test@example.test").is_ok(),
                expected
            );
            return;
        }
        let directory = std::env::temp_dir().join(format!(
            "aico-signing-lock-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let check_child = |available: bool| {
            assert!(std::process::Command::new(std::env::current_exe().unwrap())
                .args(["--exact", "signing_lock::tests::account_lock_serializes_processes_and_releases_on_close"])
                .env("AICO_SIGNING_LOCK_TEST_DIR", &directory)
                .env("AICO_SIGNING_LOCK_TEST_AVAILABLE", if available { "yes" } else { "no" })
                .status().unwrap().success());
        };
        let guard = acquire_at(&directory, " Test@Example.Test ").unwrap();
        check_child(false);
        assert!(acquire_at(&directory, "other@example.test").is_ok());
        drop(guard);
        check_child(true);
        std::fs::remove_dir_all(directory).unwrap();
    }
}
