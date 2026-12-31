//! The contract's messages, how they are framed on a connection, and what a `Perform` holds that this
//! program does not know.

use std::io::{self, Read};
use std::sync::LazyLock;

use prost::Message;
use prost_reflect::{DescriptorPool, DynamicMessage, MessageDescriptor, Value};

mod generated {
    include!(concat!(env!("OUT_DIR"), "/contract.rs"));
}

pub use generated::mica::driver::v1alpha1 as driver;
pub use generated::mica::elements::v1alpha1 as elements;
pub use generated::mica::keyboard::v1alpha1 as keyboard;
pub use generated::mica::microphone::v1alpha1 as microphone;
pub use generated::mica::monitor::v1alpha1 as monitor;
pub use generated::mica::pointer::v1alpha1 as pointer;
pub use generated::mica::speaker::v1alpha1 as speaker;

/// The longest message of either side.
const LONGEST: usize = 1 << 20;

static HOST_MESSAGE: LazyLock<Option<MessageDescriptor>> = LazyLock::new(|| {
    DescriptorPool::decode(include_bytes!(concat!(env!("OUT_DIR"), "/descriptors.bin")).as_slice())
        .ok()?
        .get_message_by_name("mica.driver.v1alpha1.HostMessage")
});

/// Reads one message's bytes.
pub fn read(from: &mut impl Read) -> io::Result<Vec<u8>> {
    let mut length = [0; 4];
    from.read_exact(&mut length)?;
    let length = u32::from_be_bytes(length) as usize;
    if length > LONGEST {
        return Err(io::Error::other("the message is too long"));
    }
    let mut data = vec![0; length];
    from.read_exact(&mut data)?;
    Ok(data)
}

/// The bytes of a message with its length before them.
pub fn framed(message: &impl Message) -> Vec<u8> {
    let length = message.encoded_len();
    let mut data = Vec::with_capacity(4 + length);
    data.extend_from_slice(&(length as u32).to_be_bytes());
    message.encode_raw(&mut data);
    data
}

/// Whether the `Perform` of a `HostMessage` holds, at any depth, a field this program does not know.
pub fn perform_has_unknown(data: &[u8]) -> bool {
    let Some(descriptor) = HOST_MESSAGE.clone() else {
        return true;
    };
    DynamicMessage::decode(descriptor, data).map_or(true, |message| {
        message
            .get_field_by_name("perform")
            .is_some_and(|perform| has_unknown(&perform))
    })
}

fn has_unknown(value: &Value) -> bool {
    match value {
        Value::Message(message) => {
            message.unknown_fields().next().is_some()
                || message.fields().any(|(_, value)| has_unknown(value))
        }
        Value::List(values) => values.iter().any(has_unknown),
        Value::Map(values) => values.values().any(has_unknown),
        _ => false,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn pressing(unknown: &[u8]) -> Vec<u8> {
        // Press { button: 272 }, then what follows it, in Action.press, Perform.pointer and
        // HostMessage.perform.
        let mut data = vec![0x08, 0x90, 0x02];
        data.extend_from_slice(unknown);
        for tag in [0x12, 0x2a, 0x22] {
            data.insert(0, data.len() as u8);
            data.insert(0, tag);
        }
        data
    }

    #[test]
    fn a_field_nobody_knows_is_seen_deep_in_a_perform() -> Result<(), prost::DecodeError> {
        let known = pressing(&[]);
        let message = driver::HostMessage::decode(known.as_slice())?;
        assert!(matches!(
            message.message,
            Some(driver::host_message::Message::Perform(driver::Perform {
                action: Some(driver::perform::Action::Pointer(_)),
                ..
            }))
        ));
        assert!(!perform_has_unknown(&known));
        assert!(perform_has_unknown(&pressing(&[0x78, 0x01])));
        Ok(())
    }

    #[test]
    fn a_field_nobody_knows_beside_a_perform_is_not_the_performs() {
        let mut data = pressing(&[]);
        data.extend_from_slice(&[0x78, 0x01]);
        assert!(!perform_has_unknown(&data));
    }

    #[test]
    fn a_message_above_the_bound_is_not_read() {
        let mut long = ((LONGEST + 1) as u32).to_be_bytes().to_vec();
        long.resize(LONGEST + 5, 0);
        assert!(read(&mut long.as_slice()).is_err());
        long[..4].copy_from_slice(&(LONGEST as u32).to_be_bytes());
        assert_eq!(read(&mut long.as_slice()).unwrap().len(), LONGEST);
    }
}
