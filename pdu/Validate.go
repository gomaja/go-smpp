package pdu

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/gomaja/go-smpp/data"
)

// ValidationError identifies a field that violates the selected profile.
// Status suggests the command_status from SMPP v3.4 §5.1.3.
type ValidationError struct {
	Field  string
	Status data.CommandStatusType
	Err    error
}

// Error describes the field and the violation.
func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s (status 0x%08x): %v", e.Field, uint32(e.Status), e.Err)
}

// Unwrap returns the validation cause.
func (e *ValidationError) Unwrap() error { return e.Err }

func nilPDU(p PDU) bool {
	if p == nil {
		return true
	}
	v := reflect.ValueOf(p)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	}
	return false
}

// Validate applies the SMPP v3.4 semantic checks.
func Validate(p PDU) error { return ValidateWith(p, ValidationProfileV34) }

// ValidateMaxima checks only mandatory field maxima, including supplied
// response fields even when the response body would be omitted.
func ValidateMaxima(p PDU) error { return ValidateWith(p, ValidationProfileMaxima) }

// ValidateWith joins all violations. No profile runs during Parse or Marshal.
func ValidateWith(p PDU, profile ValidationProfile) error {
	if nilPDU(p) {
		return ErrInvalidPDU
	}
	if profile > ValidationProfileV5Compat {
		return fmt.Errorf("unknown validation profile %d", profile)
	}
	v := validator{profile: profile}
	// SMPP v3.4 §3.1.1 and Tables 4-1–4-30: C-Octet maxima include NUL.
	switch c := p.(type) {
	case *BindRequest:
		v.credentials(c.SystemID, c.Password)
		v.text("system_type", c.SystemType, 13)
		v.text("address_range", c.AddressRange.AddressRange, 41)
	case *BindResp:
		v.text("system_id", c.SystemID, 16)
	case *Outbind:
		v.credentials(c.SystemID, c.Password)
	case *SubmitSM:
		v.service(c.ServiceType)
		v.addresses(c.SourceAddr, c.DestAddr, 21)
		v.times(c.ScheduleDeliveryTime, c.ValidityPeriod, 17)
		v.message(c.Message, c.EsmClass)
		v.esmClass(c.EsmClass, true)
	case *DeliverSM:
		v.service(c.ServiceType)
		v.addresses(c.SourceAddr, c.DestAddr, 21)
		// SMPP v3.4 Table 4-18 requires NULL. SMPP v5 Table 4-22 and
		// §§4.7.23.1–2 allow forwarding times between message centres.
		maximum := 1
		if profile == ValidationProfileV5Compat {
			maximum = 17
		}
		v.times(c.ScheduleDeliveryTime, c.ValidityPeriod, maximum)
		v.message(c.Message, c.EsmClass)
		v.esmClass(c.EsmClass, false)
	case *DataSM:
		v.udhi = c.EsmClass&data.SM_UDH_GSM != 0
		// Direction is unknown here. Accept types used in either direction.
		v.esmClass(c.EsmClass, false)
		v.service(c.ServiceType)
		v.addresses(c.SourceAddr, c.DestAddr, 65)
	case *AlertNotification:
		v.address("source_addr", c.SourceAddr, 65, data.ESME_RINVSRCADR)
		v.address("esme_addr", c.EsmeAddr, 65, data.ESME_RINVDSTADR)
	case *SubmitMulti:
		v.service(c.ServiceType)
		v.address("source_addr", c.SourceAddr, 21, data.ESME_RINVSRCADR)
		v.times(c.ScheduleDeliveryTime, c.ValidityPeriod, 17)
		v.message(c.Message, c.EsmClass)
		v.esmClass(c.EsmClass, true)
		// SMPP v3.4 §5.2.24, number_of_dests.
		if profile != ValidationProfileMaxima && len(c.DestAddrs.l) == 0 {
			v.reject("number_of_dests", data.ESME_RINVNUMDESTS, errors.New("at least one destination required"))
		}
		v.length("number_of_dests", len(c.DestAddrs.l), v.octetLimit(), data.ESME_RINVNUMDESTS)
		for i, d := range c.DestAddrs.l {
			if d.IsDistributionList() {
				v.cstring(fmt.Sprintf("dest_addr[%d].dl_name", i), d.dl.name, 21, data.ESME_RINVDLNAME)
			} else {
				v.address(fmt.Sprintf("dest_addr[%d].destination_addr", i), d.address, 21, data.ESME_RINVDSTADR)
			}
		}
	case *SubmitMultiResp:
		v.length("no_unsuccess", len(c.UnsuccessSMEs.Get()), 255, data.ESME_RINVNUMDESTS)
		v.messageID(c.MessageID, 65)
		for i, d := range c.UnsuccessSMEs.Get() {
			v.address(fmt.Sprintf("unsuccess_sme[%d].destination_addr", i), d.Address, 21, data.ESME_RINVDSTADR)
		}
	case *SubmitSMResp:
		v.messageID(c.MessageID, 65)
	case *DataSMResp:
		v.messageID(c.MessageID, 65)
	case *DeliverSMResp:
		v.messageID(c.MessageID, 1)
	case *QuerySM:
		v.messageID(c.MessageID, 65)
		v.address("source_addr", c.SourceAddr, 21, data.ESME_RINVSRCADR)
	case *QuerySMResp:
		v.messageID(c.MessageID, 65)
		v.text("final_date", c.FinalDate, 17)
	case *CancelSM:
		v.service(c.ServiceType)
		v.messageID(c.MessageID, 65)
		v.addresses(c.SourceAddr, c.DestAddr, 21)
	case *ReplaceSM:
		v.messageID(c.MessageID, 65)
		v.address("source_addr", c.SourceAddr, 21, data.ESME_RINVSRCADR)
		v.times(c.ScheduleDeliveryTime, c.ValidityPeriod, 17)
		v.message(c.Message, 0)
	}
	if profile != ValidationProfileMaxima {
		v.header(p.GetHeader())
		v.optional(p)
	}
	return errors.Join(v.errors...)
}

type validator struct {
	errors          []error
	profile         ValidationProfile
	hasShortMessage bool
	udhi            bool
}

func (v *validator) reject(field string, status data.CommandStatusType, err error) {
	v.errors = append(v.errors, &ValidationError{Field: field, Status: status, Err: err})
}
func (v *validator) cstring(field, text string, maximum int, status data.CommandStatusType) {
	v.length(field, len(text)+1, maximum, status)
	if v.profile != ValidationProfileMaxima && strings.IndexByte(text, 0) >= 0 {
		v.reject(field, status, errEmbeddedTerminator)
	}
}

func (v *validator) length(field string, length, maximum int, status data.CommandStatusType) {
	if length > maximum {
		v.errors = append(v.errors, &ValidationError{Field: field, Status: status, Err: fmt.Errorf("length %d exceeds maximum %d", length, maximum)})
	}
}
func (v *validator) text(field, text string, maximum int) {
	// SMPP v3.4 §5.1.3, Table 5-2: suggest the field-specific error code.
	status := data.ESME_RINVPARLEN
	switch field {
	case "system_id":
		status = data.ESME_RINVSYSID
	case "service_type":
		status = data.ESME_RINVSERTYP
	case "schedule_delivery_time":
		status = data.ESME_RINVSCHED
	case "validity_period":
		status = data.ESME_RINVEXPIRY
	case "message_id":
		status = data.ESME_RINVMSGID
	}
	v.cstring(field, text, maximum, status)
	if v.profile != ValidationProfileMaxima && len(text) < maximum {
		switch field {
		case "schedule_delivery_time", "validity_period", "final_date":
			// SMPP v3.4 §7.1.1 and Table 4-23. final_date records a past event.
			parsed, err := ParseTime(text)
			if err != nil || field == "final_date" && parsed.Kind == TimeRelative {
				v.reject(field, status, ErrInvalidTime)
			}
		}
	}
}
func (v *validator) credentials(id string, password Secret) {
	v.text("system_id", id, 16)
	// Avoid recording even the actual credential length in diagnostics.
	if password.Len() >= data.SM_PASS_LEN {
		v.reject("password", data.ESME_RINVPASWD, errors.New("password exceeds maximum length"))
	}
	if v.profile != ValidationProfileMaxima && strings.IndexByte(password.Value(), 0) >= 0 {
		v.reject("password", data.ESME_RINVPASWD, errEmbeddedTerminator)
	}
}
func (v *validator) service(text string)                { v.text("service_type", text, 6) }
func (v *validator) messageID(text string, maximum int) { v.text("message_id", text, maximum) }
func (v *validator) address(field string, a Address, maximum int, status data.CommandStatusType) {
	v.cstring(field, a.address, maximum, status)
}
func (v *validator) addresses(src, dst Address, maximum int) {
	v.address("source_addr", src, maximum, data.ESME_RINVSRCADR)
	v.address("destination_addr", dst, maximum, data.ESME_RINVDSTADR)
}
func (v *validator) times(schedule, validity string, maximum int) {
	v.text("schedule_delivery_time", schedule, maximum)
	v.text("validity_period", validity, maximum)
}
func (v *validator) message(m ShortMessage, esm byte) {
	v.udhi = m.effectiveEsmClass(esm)&data.SM_UDH_GSM != 0
	if v.profile != ValidationProfileMaxima {
		if err := m.validateSemanticUDHI(v.udhi); err != nil {
			v.reject("short_message", data.ESME_RINVMSGLEN, err)
		}
	}
	header := m.headerLength()
	if header < 0 {
		v.reject("short_message", data.ESME_RINVMSGLEN, ErrUDHTooLong)
		return
	}
	if v.profile != ValidationProfileMaxima && len(m.ignoredUDH) > 1 {
		v.reject("short_message", data.ESME_RINVMSGLEN, errors.New("malformed user data header"))
	}
	length := header + len(m.messageData)
	v.hasShortMessage = length > 0
	v.length("short_message", length, v.octetLimit(), data.ESME_RINVMSGLEN)
}
