package wire

import (
	"google.golang.org/protobuf/reflect/protoreflect"
)

// UnknownField answers whether m, or a message in it at any depth, carries a field its definition
// does not have.
func UnknownField(m protoreflect.ProtoMessage) bool {
	return unknownIn(m.ProtoReflect())
}

func unknownIn(m protoreflect.Message) bool {
	if len(m.GetUnknown()) > 0 {
		return true
	}
	found := false
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case f.IsMap():
			if f.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool {
					found = unknownIn(v.Message())
					return !found
				})
			}
		case f.Message() == nil:
		case f.IsList():
			for i := 0; i < v.List().Len() && !found; i++ {
				found = unknownIn(v.List().Get(i).Message())
			}
		default:
			found = unknownIn(v.Message())
		}
		return !found
	})
	return found
}
