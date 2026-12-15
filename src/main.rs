use tokio_util::sync::CancellationToken;

fn main() {
    let rt = match tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(e) => {
            eprintln!("Error: cannot start: {e}");
            std::process::exit(1);
        }
    };
    let code = rt.block_on(async {
        // Ctrl-C cancels the request in flight (and any --wait or prompt)
        // instead of killing the process mid-write.
        let cancel = CancellationToken::new();
        let c = cancel.clone();
        tokio::spawn(async move {
            if tokio::signal::ctrl_c().await.is_ok() {
                c.cancel();
            }
        });
        norkeel::run(std::env::args().collect(), norkeel::Io::process(cancel)).await
    });
    // A prompt's blocking read may still wait on standard input: leave
    // without waiting for it.
    std::process::exit(code);
}
