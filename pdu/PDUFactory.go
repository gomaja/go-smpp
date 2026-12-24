package pdu

import (
	"github.com/gomaja/go-smpp/data"
)

type pduGenerator func() PDU

var pduMap = map[data.CommandIDType]pduGenerator{
	data.BIND_TRANSMITTER:      NewBindTransmitter,
	data.BIND_TRANSMITTER_RESP: NewBindTransmitterResp,
	data.BIND_TRANSCEIVER:      NewBindTransceiver,
	data.BIND_TRANSCEIVER_RESP: NewBindTransceiverResp,
	data.BIND_RECEIVER:         NewBindReceiver,
	data.BIND_RECEIVER_RESP:    NewBindReceiverResp,
	data.UNBIND:                NewUnbind,
	data.UNBIND_RESP:           NewUnbindResp,
	data.OUTBIND:               NewOutbind,
	data.SUBMIT_SM:             NewSubmitSM,
	data.SUBMIT_SM_RESP:        NewSubmitSMResp,
	data.SUBMIT_MULTI:          NewSubmitMulti,
	data.SUBMIT_MULTI_RESP:     NewSubmitMultiResp,
	data.DELIVER_SM:            NewDeliverSM,
	data.DELIVER_SM_RESP:       NewDeliverSMResp,
	data.DATA_SM:               NewDataSM,
	data.DATA_SM_RESP:          NewDataSMResp,
	data.QUERY_SM:              NewQuerySM,
	data.QUERY_SM_RESP:         NewQuerySMResp,
	data.CANCEL_SM:             NewCancelSM,
	data.CANCEL_SM_RESP:        NewCancelSMResp,
	data.REPLACE_SM:            NewReplaceSM,
	data.REPLACE_SM_RESP:       NewReplaceSMResp,
	data.ENQUIRE_LINK:          NewEnquireLink,
	data.ENQUIRE_LINK_RESP:     NewEnquireLinkResp,
	data.ALERT_NOTIFICATION:    NewAlertNotification,
	data.GENERIC_NACK:          NewGenericNack,
}

// CreatePDUFromCmdID creates PDU from cmd id.
func CreatePDUFromCmdID(cmdID data.CommandIDType) (PDU, error) {
	if g, ok := pduMap[cmdID]; ok {
		return g(), nil
	}
	return nil, ErrUnknownCommandID
}

// The incoming header supplies its own sequence (SMPP v3.4 §5.1.4).
// Message decoders replace every field. Avoid encoding a default empty
// message or reserving list storage just to discard it on the first read.
func createPDUForUnmarshal(id data.CommandIDType) (PDU, error) {
	switch id {
	case data.BIND_TRANSMITTER:
		return newBindRequest(Transmitter, newEmptyBase()), nil
	case data.BIND_TRANSCEIVER:
		return newBindRequest(Transceiver, newEmptyBase()), nil
	case data.BIND_RECEIVER:
		return newBindRequest(Receiver, newEmptyBase()), nil
	case data.UNBIND:
		return newUnbind(newEmptyBase()), nil
	case data.OUTBIND:
		return newOutbind(newEmptyBase()), nil
	case data.SUBMIT_SM:
		return &SubmitSM{}, nil
	case data.SUBMIT_MULTI:
		return &SubmitMulti{}, nil
	case data.SUBMIT_MULTI_RESP:
		return &SubmitMultiResp{}, nil
	case data.DELIVER_SM:
		return &DeliverSM{}, nil
	case data.DATA_SM:
		return newDataSM(newEmptyBase()), nil
	case data.QUERY_SM:
		return newQuerySM(newEmptyBase()), nil
	case data.CANCEL_SM:
		return newCancelSM(newEmptyBase()), nil
	case data.REPLACE_SM:
		return &ReplaceSM{}, nil
	case data.ENQUIRE_LINK:
		return newEnquireLink(newEmptyBase()), nil
	case data.ALERT_NOTIFICATION:
		return newAlertNotification(newEmptyBase()), nil
	default:
		return CreatePDUFromCmdID(id)
	}
}
