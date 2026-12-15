//! The CLI's TLS offers the hybrid post-quantum key exchange first, and a
//! handshake with a server that speaks it settles on it.

use std::sync::Arc;

use norkeel::api::{crypto_provider, tls_config};
use rustls::NamedGroup;
use rustls::pki_types::{PrivateKeyDer, PrivatePkcs8KeyDer, ServerName};

#[test]
fn x25519mlkem768_is_offered_first() {
    let first = |p: &rustls::crypto::CryptoProvider| p.kx_groups[0].name();
    assert_eq!(first(&crypto_provider()), NamedGroup::X25519MLKEM768);
    let cfg = tls_config().expect("TLS config");
    assert_eq!(first(cfg.crypto_provider()), NamedGroup::X25519MLKEM768);
    assert_eq!(
        cfg.alpn_protocols,
        vec![b"h2".to_vec(), b"http/1.1".to_vec()]
    );
}

#[test]
fn handshake_uses_x25519mlkem768() {
    let cert = rcgen::generate_simple_self_signed(vec!["guard.test".into()]).unwrap();
    let der = cert.cert.der().clone();
    let key = PrivateKeyDer::Pkcs8(PrivatePkcs8KeyDer::from(cert.signing_key.serialize_der()));

    // The server accepts every group rustls knows, classical ones first, so
    // the hybrid wins only because the client asks for it.
    let mut server_provider = rustls::crypto::aws_lc_rs::default_provider();
    server_provider.kx_groups = rustls::crypto::aws_lc_rs::ALL_KX_GROUPS.to_vec();
    server_provider
        .kx_groups
        .sort_by_key(|g| g.name() == NamedGroup::X25519MLKEM768);
    let server_cfg = rustls::ServerConfig::builder_with_provider(Arc::new(server_provider))
        .with_safe_default_protocol_versions()
        .unwrap()
        .with_no_client_auth()
        .with_single_cert(vec![der.clone()], key)
        .unwrap();

    let mut roots = rustls::RootCertStore::empty();
    roots.add(der).unwrap();
    let client_cfg = rustls::ClientConfig::builder_with_provider(Arc::new(crypto_provider()))
        .with_safe_default_protocol_versions()
        .unwrap()
        .with_root_certificates(roots)
        .with_no_client_auth();

    let mut client = rustls::ClientConnection::new(
        Arc::new(client_cfg),
        ServerName::try_from("guard.test").unwrap(),
    )
    .unwrap();
    let mut server = rustls::ServerConnection::new(Arc::new(server_cfg)).unwrap();
    for _ in 0..10 {
        if !client.is_handshaking() && !server.is_handshaking() {
            break;
        }
        let mut buf = Vec::new();
        while client.wants_write() {
            client.write_tls(&mut buf).unwrap();
        }
        server.read_tls(&mut buf.as_slice()).unwrap();
        server.process_new_packets().unwrap();
        let mut buf = Vec::new();
        while server.wants_write() {
            server.write_tls(&mut buf).unwrap();
        }
        client.read_tls(&mut buf.as_slice()).unwrap();
        client.process_new_packets().unwrap();
    }
    assert!(!client.is_handshaking(), "the handshake did not finish");
    let group = client.negotiated_key_exchange_group().map(|g| g.name());
    assert_eq!(group, Some(NamedGroup::X25519MLKEM768));
    assert_eq!(
        client.protocol_version(),
        Some(rustls::ProtocolVersion::TLSv1_3)
    );
}
