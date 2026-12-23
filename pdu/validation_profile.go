package pdu

import (
	"errors"
	"fmt"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-sms/encoding/tpdu"
)

// ValidationProfile selects opt-in checks. V5Compat permits deliver_sm
// times and checks congestion_state. It does not enable v5 commands.
type ValidationProfile uint8

const (
	ValidationProfileMaxima ValidationProfile = iota
	ValidationProfileV34
	ValidationProfileV5Compat
)

// SMPP v3.4 §§5.3.2.9, 5.3.2.20–25, 5.3.2.31, 5.3.2.35, 5.3.2.44.
// Check every instance, including duplicates hidden by first-value getters.
var fixedTLVs = map[Tag]struct {
	name string
	size int
}{
	TagQosTimeToLive:      {"qos_time_to_live", 4},
	TagSourcePort:         {"source_port", 2},
	TagDestinationPort:    {"destination_port", 2},
	TagSarMsgRefNum:       {"sar_msg_ref_num", 2},
	TagSarTotalSegments:   {"sar_total_segments", 1},
	TagSarSegmentSeqnum:   {"sar_segment_seqnum", 1},
	TagScInterfaceVersion: {"sc_interface_version", 1},
	TagNetworkErrorCode:   {"network_error_code", 3},
	TagMessageStateOption: {"message_state", 1},
	TagUssdServiceOp:      {"ussd_service_op", 1},
	TagCongestionState:    {"congestion_state", 1},
}

// TS 23.040 §9.2.3.24. UDHL must fit the field and the IEs must
// fill it exactly. The decoder ignores a malformed nonempty header.
func validateRawUDH(payload []byte, field string) error {
	if len(payload) == 0 {
		return nil
	}
	if 1+int(payload[0]) > len(payload) {
		return fmt.Errorf("declared UDH exceeds %s", field)
	}
	var header tpdu.UserDataHeader
	n, err := header.UnmarshalBinary(payload)
	if err != nil {
		return err
	}
	if n > 1 && len(header) == 0 {
		return errors.New("malformed user data header")
	}
	return nil
}

func (v *validator) optional(p PDU) {
	fields := p.GetOptionalParameters()
	var hasSAR bool
	for _, f := range fields {
		switch f.Tag {
		case TagMessagePayload:
			// SMPP v3.4 §§4.4.1, 4.6.1 and 5.3.2.32 require sm_length=0.
			if v.hasShortMessage {
				v.reject("message_payload", data.ESME_ROPTPARNOTALLWD, errors.New("short_message and message_payload are mutually exclusive"))
			} else if v.udhi {
				// SMPP v3.4 §5.2.12 and v5 §4.7.12 also cover message_payload.
				if err := validateRawUDH(f.Data, "message_payload"); err != nil {
					v.reject("message_payload", data.ESME_RINVMSGLEN, err)
				}
			}
		case TagSarMsgRefNum, TagSarTotalSegments, TagSarSegmentSeqnum:
			hasSAR = true
		case TagReceiptedMessageID:
			// §5.3.2.12 includes the terminator in the 65-octet maximum.
			if len(f.Data) < 1 || len(f.Data) > 65 {
				v.reject("receipted_message_id", data.ESME_RINVPARLEN, errors.New("expected 1..65 octets"))
			} else if _, err := f.CString(); err != nil {
				v.reject("receipted_message_id", data.ESME_RINVOPTPARAMVAL, err)
			}
		case TagCallbackNum:
			if _, err := f.CallbackNumber(); err != nil {
				v.reject("callback_num", data.ESME_RINVOPTPARAMVAL, err)
			}
		case TagCongestionState:
			if v.profile != ValidationProfileV5Compat {
				continue
			}
		}
		spec, known := fixedTLVs[f.Tag]
		if !known {
			continue
		}
		// SMPP v3.4 §5.2.12 and v5 §4.7.12. On GSM, UDH carries
		// concatenation and port addressing instead of these TLVs.
		if v.udhi {
			switch f.Tag {
			case TagSourcePort, TagDestinationPort, TagSarMsgRefNum, TagSarTotalSegments, TagSarSegmentSeqnum:
				v.reject(spec.name, data.ESME_ROPTPARNOTALLWD, errors.New("TLV incompatible with GSM UDHI"))
			}
		}
		if len(f.Data) != spec.size {
			v.reject(spec.name, data.ESME_RINVPARLEN, fmt.Errorf("expected %d octets, got %d", spec.size, len(f.Data)))
			continue
		}
		switch f.Tag {
		case TagMessageStateOption:
			if _, err := f.MessageState(); err != nil {
				v.reject(spec.name, data.ESME_RINVOPTPARAMVAL, err)
			}
		case TagCongestionState:
			if !CongestionState(f.Data[0]).Valid() {
				v.reject(spec.name, data.ESME_RINVOPTPARAMVAL, errors.New("congestion exceeds 100"))
			}
		}
	}
	if hasSAR {
		// SAR uses first occurrences. Individual widths were reported above.
		b := base{OptionalParameters: fields}
		_, _, err := b.SAR()
		switch err {
		case errIncompleteSAR:
			v.reject("sar", data.ESME_RMISSINGOPTPARAM, err)
		case errInvalidSAR:
			v.reject("sar", data.ESME_RINVOPTPARAMVAL, err)
		}
	}
}
