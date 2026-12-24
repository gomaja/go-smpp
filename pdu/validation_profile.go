package pdu

import (
	"errors"
	"fmt"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-sms/encoding/tpdu"
)

// ValidationProfile selects opt-in checks. V5Compat applies v5 bounds
// and TLV rules to shared PDUs. It does not enable v5 commands.
type ValidationProfile uint8

const (
	ValidationProfileMaxima ValidationProfile = iota
	ValidationProfileV34
	ValidationProfileV5Compat
)

// SMPP v3.4 §§5.2.21–24 and v5 §§4.7.17, 4.7.26, 4.7.28.
func (v *validator) octetLimit() int {
	if v.profile == ValidationProfileV5Compat {
		return 255
	}
	return 254
}

func (v *validator) header(h Header) {
	// SMPP v3.4 §§4.3.1, 5.1.3–4 and v5 §§3.2.1.3, 4.1.4.1, 4.7.24.
	// An unpaired response template has no sequence until paired. A
	// generic_nack may itself carry zero when the header was unreadable.
	if h.SequenceNumber < 0 || h.SequenceNumber == 0 && h.CommandID > 0 {
		v.reject("sequence_number", data.ESME_RUNKNOWNERR, errors.New("sequence outside 1..0x7fffffff"))
	}
	if h.CommandID >= 0 && h.CommandStatus != data.ESME_ROK {
		v.reject("command_status", data.ESME_RUNKNOWNERR, errors.New("request status must be zero"))
	}
	if h.CommandID == data.GENERIC_NACK && h.CommandStatus == data.ESME_ROK {
		v.reject("command_status", data.ESME_RUNKNOWNERR, errors.New("generic_nack requires an error status"))
	}
}

func (v *validator) esmClass(esm byte, submission bool) {
	if v.profile == ValidationProfileMaxima {
		return
	}
	// SMPP v3.4 §§2.10.3, 4.4, 4.5, 5.2.12 and v5 §4.7.12 Table 4-48.
	// Bits 5..2 form one message type, independent of UDHI and reply path.
	if submission && v.profile == ValidationProfileV34 {
		if esm&3 == 2 {
			v.reject("esm_class", data.ESME_RINVESMCLASS, errors.New("transaction mode requires data_sm"))
		}
		switch esm & 0x3c {
		case 0, 0x08, 0x10:
			return
		}
	} else {
		switch esm & 0x3c {
		case 0, 0x04, 0x08, 0x10, 0x18, 0x20:
			return
		}
	}
	v.reject("esm_class", data.ESME_RINVESMCLASS, errors.New("reserved message type"))
}

// SMPP v3.4 §§5.3.2.1–10, 13–14, 17–31, 33–35, 37, 39–44.
// Check every instance, including duplicates hidden by first-value getters.
var fixedTLVs = map[Tag]struct {
	name string
	size int
}{
	TagDestAddrSubunit:        {"dest_addr_subunit", 1},
	TagSourceAddrSubunit:      {"source_addr_subunit", 1},
	TagDestNetworkType:        {"dest_network_type", 1},
	TagSourceNetworkType:      {"source_network_type", 1},
	TagDestBearerType:         {"dest_bearer_type", 1},
	TagSourceBearerType:       {"source_bearer_type", 1},
	TagDestTelematicsID:       {"dest_telematics_id", 2},
	TagSourceTelematicsID:     {"source_telematics_id", 1},
	TagQosTimeToLive:          {"qos_time_to_live", 4},
	TagPayloadType:            {"payload_type", 1},
	TagMsMsgWaitFacilities:    {"ms_msg_wait_facilities", 1},
	TagPrivacyIndicator:       {"privacy_indicator", 1},
	TagUserMessageReference:   {"user_message_reference", 2},
	TagUserResponseCode:       {"user_response_code", 1},
	TagLanguageIndicator:      {"language_indicator", 1},
	TagSourcePort:             {"source_port", 2},
	TagDestinationPort:        {"destination_port", 2},
	TagSarMsgRefNum:           {"sar_msg_ref_num", 2},
	TagSarTotalSegments:       {"sar_total_segments", 1},
	TagSarSegmentSeqnum:       {"sar_segment_seqnum", 1},
	TagScInterfaceVersion:     {"sc_interface_version", 1},
	TagDisplayTime:            {"display_time", 1},
	TagMsValidity:             {"ms_validity", 1},
	TagDpfResult:              {"dpf_result", 1},
	TagSetDpf:                 {"set_dpf", 1},
	TagMsAvailabilityStatus:   {"ms_availability_status", 1},
	TagNetworkErrorCode:       {"network_error_code", 3},
	TagDeliveryFailureReason:  {"delivery_failure_reason", 1},
	TagMoreMessagesToSend:     {"more_messages_to_send", 1},
	TagMessageStateOption:     {"message_state", 1},
	TagCallbackNumPresInd:     {"callback_num_pres_ind", 1},
	TagNumberOfMessages:       {"number_of_messages", 1},
	TagSmsSignal:              {"sms_signal", 2},
	TagAlertOnMessageDelivery: {"alert_on_message_delivery", 0},
	TagItsReplyType:           {"its_reply_type", 1},
	TagItsSessionInfo:         {"its_session_info", 2},
	TagUssdServiceOp:          {"ussd_service_op", 1},
	TagCongestionState:        {"congestion_state", 1},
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
		// SMPP v3.4 §3.2.4.1. Even vendor tags have a two-octet length.
		if len(f.Data) > 65535 {
			v.reject("tlv_length", data.ESME_RINVPARLEN, fmt.Errorf("tag %s exceeds 65535 octets", f.Tag.Hex()))
			continue
		}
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
		case TagReceiptedMessageID, TagAdditionalStatusInfoText:
			// SMPP v3.4 §§5.3.2.11–12 and v5 §§4.8.4.1, 4.8.4.47.
			name, limit := "receipted_message_id", 65
			if f.Tag == TagAdditionalStatusInfoText {
				name, limit = "additional_status_info_text", 256
			}
			if len(f.Data) < 1 || len(f.Data) > limit {
				v.reject(name, data.ESME_RINVPARLEN, fmt.Errorf("expected 1..%d octets", limit))
			} else if _, err := f.CString(); err != nil {
				v.reject(name, data.ESME_RINVOPTPARAMVAL, err)
			}
		case TagSourceSubaddress, TagDestSubaddress:
			// SMPP v3.4 §§5.3.2.15–16 and v5 §§4.8.4.28, 4.8.4.60.
			name := "source_subaddress"
			if f.Tag == TagDestSubaddress {
				name = "dest_subaddress"
				if _, multi := p.(*SubmitMulti); multi {
					v.reject(name, data.ESME_ROPTPARNOTALLWD, errors.New("not supported in submit_multi"))
				}
			}
			if len(f.Data) < 2 || len(f.Data) > 23 {
				v.reject(name, data.ESME_RINVPARLEN, errors.New("expected 2..23 octets"))
			}
		case TagCallbackNumAtag:
			// SMPP v3.4 §5.3.2.38 and v5 §4.8.4.16 include the coding octet.
			if len(f.Data) < 1 || len(f.Data) > 65 {
				v.reject("callback_num_atag", data.ESME_RINVPARLEN, errors.New("expected 1..65 octets"))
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
		if v.profile == ValidationProfileV5Compat {
			// SMPP v5 §§4.8.4.2, 4.8.4.41 extend the v3.4 widths.
			switch f.Tag {
			case TagAlertOnMessageDelivery:
				if len(f.Data) == 1 {
					if f.Data[0] > 3 {
						v.reject(spec.name, data.ESME_RINVOPTPARAMVAL, errors.New("reserved alert mode"))
					}
					continue
				}
			case TagMsValidity:
				if len(f.Data) == 4 {
					if f.Data[0] != 4 || f.Data[1] > 6 {
						v.reject(spec.name, data.ESME_RINVOPTPARAMVAL, errors.New("invalid relative validity mode or unit"))
					}
					continue
				}
			}
		}
		if len(f.Data) != spec.size {
			v.reject(spec.name, data.ESME_RINVPARLEN, fmt.Errorf("expected %d octets, got %d", spec.size, len(f.Data)))
			continue
		}
		switch f.Tag {
		case TagSarTotalSegments, TagSarSegmentSeqnum:
			// SMPP v3.4 §§5.3.2.23–24 require nonzero values on every instance.
			if f.Data[0] == 0 {
				v.reject(spec.name, data.ESME_RINVOPTPARAMVAL, errInvalidSAR)
			}
		case TagMsValidity:
			if f.Data[0] > 3 {
				v.reject(spec.name, data.ESME_RINVOPTPARAMVAL, errors.New("invalid validity mode"))
			}
		case TagMessageStateOption:
			// SMPP v5 §§4.7.15, 4.8.4.37 add SCHEDULED and SKIPPED.
			if v.profile == ValidationProfileV5Compat && f.Data[0] <= 9 {
				switch p.(type) {
				case *DeliverSM, *DataSM:
					continue
				}
			}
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
