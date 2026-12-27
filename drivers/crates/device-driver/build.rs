//! Generates the Driver contract's Rust messages from its `.proto` at build time, and keeps the
//! descriptors, by which a field this program does not know is told. `protox` is a pure-Rust
//! protobuf compiler, so the build needs no `protoc`.

use std::path::PathBuf;

use prost::Message;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let protos =
        PathBuf::from(std::env::var("CARGO_MANIFEST_DIR")?).join("../../../lib/computerapi/proto");
    let descriptors = protox::compile(["mica/driver/v1alpha1/driver.proto"], [&protos])?;
    let out = PathBuf::from(std::env::var("OUT_DIR")?);
    std::fs::write(out.join("descriptors.bin"), descriptors.encode_to_vec())?;
    prost_build::Config::new()
        .include_file("contract.rs")
        .compile_fds(descriptors)?;
    println!("cargo:rerun-if-changed={}", protos.display());
    Ok(())
}
