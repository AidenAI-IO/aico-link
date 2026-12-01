//! Interactive Apple signing stays in a local console; no credentials cross the Launcher API.
mod signing_lock;
use apple_codesign_quick::{
    BundleSigningSettings, ProvisioningProfile, RustCryptoCmsSigner, sign_bundle,
};
use isideload::{
    anisette::{AnisetteClientInfo, remote_v3::RemoteV3AnisetteProvider},
    auth::apple_account::{AppleAccount, TwoFactorCallbackParams, TwoFactorCallbackResponse},
    dev::{
        app_ids::AppIdsApi, developer_session::DeveloperSession, devices::DevicesApi,
        teams::TeamsApi,
    },
    sideload::{builder::MaxCertsBehavior, cert_identity::CertificateIdentity},
    util::{callbacks::MaxCertsCallbackBox, keyring_storage::KeyringStorage},
};
use rootcause::prelude::*;
use std::{
    collections::HashMap,
    io::{self, Write},
    path::{Path, PathBuf},
};
use zeroize::Zeroizing;

const BASE_ID: &str = "io.aiden.aico.WebDriverAgentRunner.xctrunner";

fn prompt(message: &str) -> Result<String, Report> {
    print!("{message}");
    io::stdout().flush()?;
    let mut answer = String::new();
    if io::stdin().read_line(&mut answer)? == 0 {
        bail!("Input closed; signing cancelled");
    }
    Ok(answer.trim().to_string())
}

async fn two_factor(params: TwoFactorCallbackParams) -> Result<TwoFactorCallbackResponse, Report> {
    println!("Approve Apple's sign-in request on your trusted device.");
    for number in &params.numbers {
        println!(
            "SMS alternative: p{} ({})",
            number.id, number.number_with_dial_code
        );
    }
    if params.unknown {
        println!("Apple rejected the previous method. Choose another method below.");
    }
    let answer = Zeroizing::new(rpassword::prompt_password(
        "Verification code, d for trusted devices, r to resend, or p<number>: ",
    )?);
    let value = answer.trim();
    match value {
        "d" => Ok(TwoFactorCallbackResponse::SendToDevices),
        "r" if !params.unknown => Ok(TwoFactorCallbackResponse::ResendCode),
        _ if value.starts_with('p') => {
            let id = value[1..].parse::<u32>()?;
            if !params.numbers.iter().any(|n| n.id == id) {
                bail!("Unknown SMS destination");
            }
            Ok(TwoFactorCallbackResponse::SendSms(id))
        }
        _ if value.len() == 6 && value.bytes().all(|b| b.is_ascii_digit()) => {
            Ok(TwoFactorCallbackResponse::SubmitCode(value.to_string()))
        }
        _ => bail!("Signing cancelled: enter a six digit code or a listed method"),
    }
}

fn read_info(path: &Path) -> Result<plist::Dictionary, Report> {
    Ok(plist::Value::from_file(path.join("Info.plist"))?
        .into_dictionary()
        .ok_or_else(|| report!("Invalid Info.plist"))?)
}

fn validate_profile(
    profile: &ProvisioningProfile,
    team: &str,
    bundle: &str,
    udid: &str,
) -> Result<(), Report> {
    validate_profile_values(
        profile.plist(),
        profile.entitlements(),
        profile.team_id(),
        team,
        bundle,
        udid,
    )
}

fn validate_profile_values(
    data: &plist::Dictionary,
    entitlements: &plist::Dictionary,
    profile_team: &str,
    team: &str,
    bundle: &str,
    udid: &str,
) -> Result<(), Report> {
    if profile_team != team
        || entitlements
            .get("application-identifier")
            .and_then(plist::Value::as_string)
            .is_none_or(|identifier| {
                !data
                    .get("ApplicationIdentifierPrefix")
                    .and_then(plist::Value::as_array)
                    .is_some_and(|prefixes| {
                        prefixes.iter().any(|prefix| {
                            prefix.as_string().is_some_and(|prefix| {
                                !prefix.is_empty() && identifier == format!("{prefix}.{bundle}")
                            })
                        })
                    })
            })
        || entitlements
            .get("get-task-allow")
            .and_then(plist::Value::as_boolean)
            != Some(true)
        || !data
            .get("ProvisionedDevices")
            .and_then(plist::Value::as_array)
            .is_some_and(|devices| {
                devices
                    .iter()
                    .any(|device| device.as_string() == Some(udid))
            })
        || !data
            .get("ExpirationDate")
            .and_then(plist::Value::as_date)
            .is_some_and(|expiry| {
                std::time::SystemTime::from(expiry) > std::time::SystemTime::now()
            })
    {
        bail!(
            "Apple returned a profile that is expired or does not authorize development on this iPhone and runner"
        );
    }
    Ok(())
}

async fn run() -> Result<(), Report> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    if args.len() % 2 != 0 {
        bail!(
            "Expected --app, --udid, --device-name, --result and optional --expected-runner / --anisette-url"
        );
    }
    let args: HashMap<&str, &str> = args
        .chunks(2)
        .map(|p| (p[0].as_str(), p[1].as_str()))
        .collect();
    let required = |key| {
        args.get(key)
            .copied()
            .ok_or_else(|| report!("Missing {key}"))
    };
    let app = PathBuf::from(required("--app")?);
    let udid = required("--udid")?;
    let output = PathBuf::from(required("--result")?);
    let name = required("--device-name")?;
    let email = prompt("Apple ID: ")?.to_lowercase();
    if email.is_empty() {
        bail!("Signing cancelled");
    }
    let password = Zeroizing::new(rpassword::prompt_password(
        "Apple ID password (not saved): ",
    )?);
    let storage_name = "io.aiden.aico.wda-sign";
    let mut anisette = RemoteV3AnisetteProvider::default()?
        .set_storage(Box::new(KeyringStorage::new(storage_name.into())))
        .set_client_info_override(Some(AnisetteClientInfo {
            client_info: "<MacBookPro17,1> <Mac OS X;27.2.1;26B131> <com.apple.AuthKit/1 (com.apple.akd/1.0)>".into(),
            user_agent: "akd/1.0 CFNetwork/3896.200.61 Darwin/27.2.0".into(),
        }));
    if let Some(url) = args.get("--anisette-url") {
        if !url.starts_with("https://") {
            bail!("The anisette server must use HTTPS");
        }
        anisette = anisette.set_url(url);
    }
    println!("Signing in to Apple. Password and verification codes are not saved.");
    let mut account = AppleAccount::builder(&email)
        .anisette_provider(anisette)
        .err_429_retries(Some(0))
        .login(&password, two_factor)
        .await?;
    drop(password);
    let mut session = DeveloperSession::from_account(&mut account).await?;
    let teams = session.list_teams().await?;
    if teams.is_empty() {
        bail!(
            "No Apple development team. Accept Apple's developer agreement for this account first."
        );
    }
    let index = if teams.len() == 1 {
        0
    } else {
        for (i, team) in teams.iter().enumerate() {
            println!(
                "{}: {} ({})",
                i + 1,
                team.name.as_deref().unwrap_or("Team"),
                team.team_id
            );
        }
        prompt("Select team number: ")?
            .parse::<usize>()?
            .checked_sub(1)
            .filter(|i| *i < teams.len())
            .ok_or_else(|| report!("Invalid team number"))?
    };
    let team = &teams[index];
    let bundle_id = format!("{BASE_ID}.{}", team.team_id);
    if let Some(expected) = args.get("--expected-runner") {
        if *expected != bundle_id {
            bail!(
                "Use the original Apple team to renew this runner; the existing app is preserved."
            );
        }
    }
    session
        .ensure_device_registered(team, name, udid, None)
        .await?;
    let identity_lock = signing_lock::acquire(&email)?;
    let no_revoke: MaxCertsBehavior<MaxCertsCallbackBox> = MaxCertsBehavior::Error;
    let identity = CertificateIdentity::retrieve(
        "Aico WDA",
        &email,
        &mut session,
        team,
        &KeyringStorage::new(storage_name.into()),
        &no_revoke,
    )
    .await
    .context("Cannot get signing identity. No other certificates were revoked.")?;
    let ids = session.list_app_ids(team, None).await?;
    let app_id = if let Some(id) = ids
        .app_ids
        .into_iter()
        .find(|id| id.identifier == bundle_id)
    {
        id
    } else {
        session
            .add_app_id(team, "Aico WebDriverAgent", &bundle_id, None)
            .await?
    };
    let profile = session
        .download_team_provisioning_profile(team, &app_id, None)
        .await?;
    let parsed = ProvisioningProfile::parse(profile.encoded_profile.as_ref())?;
    validate_profile(&parsed, &team.team_id, &bundle_id, udid)?;
    drop(identity_lock);
    let chain = identity.profile_to_certificate_chain(&parsed)?;
    let signer = RustCryptoCmsSigner::new(identity.private_key, identity.certificate, chain);
    let mut info = read_info(&app)?;
    info.insert("CFBundleIdentifier".into(), bundle_id.clone().into());
    plist::to_file_binary(app.join("Info.plist"), &info)?;
    let test = app.join("PlugIns/WebDriverAgentRunner.xctest");
    let mut test_info = read_info(&test)?;
    test_info.insert(
        "CFBundleIdentifier".into(),
        format!("{bundle_id}.tests").into(),
    );
    plist::to_file_binary(test.join("Info.plist"), &test_info)?;
    // Only the runner app is provisioned. XCTest and framework bundles are signed recursively.
    let mut settings =
        BundleSigningSettings::new(&team.team_id, parsed.entitlements().clone(), Some(&signer));
    settings.embedded_mobileprovision = Some(profile.encoded_profile.as_ref());
    sign_bundle(&app, &settings)?;
    let profile_path = output.with_extension("mobileprovision");
    std::fs::write(&profile_path, profile.encoded_profile.as_ref())?;
    std::fs::write(
        output,
        serde_json::to_vec_pretty(&serde_json::json!({
            "bundle_id": bundle_id, "profile": profile_path,
            "expires_at": profile.date_expire.to_xml_format(), "team_id": team.team_id,
        }))?,
    )?;
    println!("WDA signed. The signing identity is kept in the OS credential store for renewal.");
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rejects_a_profile_for_another_device_or_non_development_install() {
        let mut data = plist::Dictionary::new();
        data.insert(
            "ApplicationIdentifierPrefix".into(),
            vec![plist::Value::String("TEAM".into())].into(),
        );
        data.insert(
            "ProvisionedDevices".into(),
            vec![plist::Value::String("phone".into())].into(),
        );
        data.insert(
            "ExpirationDate".into(),
            plist::Value::Date(
                (std::time::SystemTime::now() + std::time::Duration::from_secs(3600)).into(),
            ),
        );
        let mut entitlements = plist::Dictionary::new();
        entitlements.insert("application-identifier".into(), "TEAM.runner".into());
        entitlements.insert("get-task-allow".into(), true.into());
        assert!(
            validate_profile_values(&data, &entitlements, "TEAM", "TEAM", "runner", "phone")
                .is_ok()
        );
        data.insert(
            "ApplicationIdentifierPrefix".into(),
            vec![plist::Value::String("LEGACY".into())].into(),
        );
        entitlements.insert("application-identifier".into(), "LEGACY.runner".into());
        assert!(
            validate_profile_values(&data, &entitlements, "TEAM", "TEAM", "runner", "phone")
                .is_ok()
        );
        entitlements.insert("application-identifier".into(), "OTHER.runner".into());
        assert!(
            validate_profile_values(&data, &entitlements, "TEAM", "TEAM", "runner", "phone")
                .is_err()
        );
        data.insert(
            "ApplicationIdentifierPrefix".into(),
            vec![plist::Value::String("TEAM".into())].into(),
        );
        entitlements.insert("application-identifier".into(), "TEAM.runner".into());
        assert!(
            validate_profile_values(&data, &entitlements, "TEAM", "TEAM", "runner", "other")
                .is_err()
        );
        assert!(
            validate_profile_values(&data, &entitlements, "TEAM", "OTHER", "runner", "phone")
                .is_err()
        );
        assert!(
            validate_profile_values(
                &data,
                &entitlements,
                "TEAM",
                "TEAM",
                "another.runner",
                "phone"
            )
            .is_err()
        );
        entitlements.insert("get-task-allow".into(), false.into());
        assert!(
            validate_profile_values(&data, &entitlements, "TEAM", "TEAM", "runner", "phone")
                .is_err()
        );
        entitlements.insert("get-task-allow".into(), true.into());
        data.insert(
            "ExpirationDate".into(),
            plist::Value::Date(std::time::SystemTime::UNIX_EPOCH.into()),
        );
        assert!(
            validate_profile_values(&data, &entitlements, "TEAM", "TEAM", "runner", "phone")
                .is_err()
        );
    }
}

#[tokio::main]
async fn main() {
    let _ = rustls::crypto::ring::default_provider().install_default();
    if isideload::init().is_err() {
        eprintln!("Cannot initialize signing");
        std::process::exit(1);
    }
    // Do not install a tracing subscriber: upstream authentication reports can contain private data.
    if let Err(error) = run().await {
        eprintln!("Signing failed: {error}");
        std::process::exit(1);
    }
}
