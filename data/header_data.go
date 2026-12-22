//go:generate stringer -type=CommandStatusType,CommandIDType -output header_data_string.go

package data

// CommandStatusType is type of command status
type CommandStatusType int32

// CommandIDType is type of command id.
type CommandIDType int32

const (
	// SMPP Command ID Set
	GENERIC_NACK          = CommandIDType(-2147483648)
	BIND_RECEIVER         = CommandIDType(0x00000001)
	BIND_RECEIVER_RESP    = CommandIDType(-2147483647)
	BIND_TRANSMITTER      = CommandIDType(0x00000002)
	BIND_TRANSMITTER_RESP = CommandIDType(-2147483646)
	QUERY_SM              = CommandIDType(0x00000003)
	QUERY_SM_RESP         = CommandIDType(-2147483645)
	SUBMIT_SM             = CommandIDType(0x00000004)
	SUBMIT_SM_RESP        = CommandIDType(-2147483644)
	DELIVER_SM            = CommandIDType(0x00000005)
	DELIVER_SM_RESP       = CommandIDType(-2147483643)
	UNBIND                = CommandIDType(0x00000006)
	UNBIND_RESP           = CommandIDType(-2147483642)
	REPLACE_SM            = CommandIDType(0x00000007)
	REPLACE_SM_RESP       = CommandIDType(-2147483641)
	CANCEL_SM             = CommandIDType(0x00000008)
	CANCEL_SM_RESP        = CommandIDType(-2147483640)
	BIND_TRANSCEIVER      = CommandIDType(0x00000009)
	BIND_TRANSCEIVER_RESP = CommandIDType(-2147483639)
	OUTBIND               = CommandIDType(0x0000000B)
	ENQUIRE_LINK          = CommandIDType(0x00000015)
	ENQUIRE_LINK_RESP     = CommandIDType(-2147483627)
	SUBMIT_MULTI          = CommandIDType(0x00000021)
	SUBMIT_MULTI_RESP     = CommandIDType(-2147483615)
	ALERT_NOTIFICATION    = CommandIDType(0x00000102)
	DATA_SM               = CommandIDType(0x00000103)
	DATA_SM_RESP          = CommandIDType(-2147483389)
)

const (
	// SMPP v3.4 §5.1.3, Table 5-2. Reserved status values are intentionally unnamed.
	ESME_ROK           = CommandStatusType(0x00000000)
	ESME_RINVMSGLEN    = CommandStatusType(0x00000001)
	ESME_RINVCMDLEN    = CommandStatusType(0x00000002)
	ESME_RINVCMDID     = CommandStatusType(0x00000003)
	ESME_RINVBNDSTS    = CommandStatusType(0x00000004)
	ESME_RALYBND       = CommandStatusType(0x00000005)
	ESME_RINVPRTFLG    = CommandStatusType(0x00000006)
	ESME_RINVREGDLVFLG = CommandStatusType(0x00000007)
	ESME_RSYSERR       = CommandStatusType(0x00000008)
	ESME_RINVSRCADR    = CommandStatusType(0x0000000A)
	ESME_RINVDSTADR    = CommandStatusType(0x0000000B)
	ESME_RINVMSGID     = CommandStatusType(0x0000000C)
	ESME_RBINDFAIL     = CommandStatusType(0x0000000D)
	ESME_RINVPASWD     = CommandStatusType(0x0000000E)
	ESME_RINVSYSID     = CommandStatusType(0x0000000F)
	ESME_RCANCELFAIL   = CommandStatusType(0x00000011)
	ESME_RREPLACEFAIL  = CommandStatusType(0x00000013)
	ESME_RMSGQFUL      = CommandStatusType(0x00000014)
	ESME_RINVSERTYP    = CommandStatusType(0x00000015)

	ESME_RINVNUMDESTS = CommandStatusType(0x00000033)
	ESME_RINVDLNAME   = CommandStatusType(0x00000034)

	ESME_RINVDESTFLAG = CommandStatusType(0x00000040)
	ESME_RINVSUBREP   = CommandStatusType(0x00000042)
	ESME_RINVESMCLASS = CommandStatusType(0x00000043)
	ESME_RCNTSUBDL    = CommandStatusType(0x00000044)
	ESME_RSUBMITFAIL  = CommandStatusType(0x00000045)
	ESME_RINVSRCTON   = CommandStatusType(0x00000048)
	ESME_RINVSRCNPI   = CommandStatusType(0x00000049)
	ESME_RINVDSTTON   = CommandStatusType(0x00000050)
	ESME_RINVDSTNPI   = CommandStatusType(0x00000051)
	ESME_RINVSYSTYP   = CommandStatusType(0x00000053)
	ESME_RINVREPFLAG  = CommandStatusType(0x00000054)
	ESME_RINVNUMMSGS  = CommandStatusType(0x00000055)
	ESME_RTHROTTLED   = CommandStatusType(0x00000058)

	ESME_RINVSCHED    = CommandStatusType(0x00000061)
	ESME_RINVEXPIRY   = CommandStatusType(0x00000062)
	ESME_RINVDFTMSGID = CommandStatusType(0x00000063)
	ESME_RX_T_APPN    = CommandStatusType(0x00000064)
	ESME_RX_P_APPN    = CommandStatusType(0x00000065)
	ESME_RX_R_APPN    = CommandStatusType(0x00000066)
	ESME_RQUERYFAIL   = CommandStatusType(0x00000067)

	ESME_RINVOPTPARSTREAM = CommandStatusType(0x000000C0)
	ESME_ROPTPARNOTALLWD  = CommandStatusType(0x000000C1)
	ESME_RINVPARLEN       = CommandStatusType(0x000000C2)
	ESME_RMISSINGOPTPARAM = CommandStatusType(0x000000C3)
	ESME_RINVOPTPARAMVAL  = CommandStatusType(0x000000C4)
	ESME_RDELIVERYFAILURE = CommandStatusType(0x000000FE)
	ESME_RUNKNOWNERR      = CommandStatusType(0x000000FF)
)

// Desc describes a standard command status (SMPP v3.4 §5.1.3, Table 5-2).
func (i CommandStatusType) Desc() string {
	switch i {
	case ESME_ROK:
		return "No error"
	case ESME_RINVMSGLEN:
		return "Invalid message length"
	case ESME_RINVCMDLEN:
		return "Invalid command length"
	case ESME_RINVCMDID:
		return "Invalid command ID"
	case ESME_RINVBNDSTS:
		return "Incorrect bind state for command"
	case ESME_RALYBND:
		return "Already bound"
	case ESME_RINVPRTFLG:
		return "Invalid priority flag"
	case ESME_RINVREGDLVFLG:
		return "Invalid registered delivery flag"
	case ESME_RSYSERR:
		return "System error"
	case ESME_RINVSRCADR:
		return "Invalid source address"
	case ESME_RINVDSTADR:
		return "Invalid destination address"
	case ESME_RINVMSGID:
		return "Invalid message ID"
	case ESME_RBINDFAIL:
		return "Bind failed"
	case ESME_RINVPASWD:
		return "Invalid password"
	case ESME_RINVSYSID:
		return "Invalid system ID"
	case ESME_RCANCELFAIL:
		return "Cancellation failed"
	case ESME_RREPLACEFAIL:
		return "Replacement failed"
	case ESME_RMSGQFUL:
		return "Message queue full"
	case ESME_RINVSERTYP:
		return "Invalid service type"
	case ESME_RINVNUMDESTS:
		return "Invalid number of destinations"
	case ESME_RINVDLNAME:
		return "Invalid distribution list name"
	case ESME_RINVDESTFLAG:
		return "Invalid destination flag"
	case ESME_RINVSUBREP:
		return "Invalid submit with replacement"
	case ESME_RINVESMCLASS:
		return "Invalid esm_class"
	case ESME_RCNTSUBDL:
		return "Cannot submit to distribution list"
	case ESME_RSUBMITFAIL:
		return "Submission failed"
	case ESME_RINVSRCTON:
		return "Invalid source TON"
	case ESME_RINVSRCNPI:
		return "Invalid source NPI"
	case ESME_RINVDSTTON:
		return "Invalid destination TON"
	case ESME_RINVDSTNPI:
		return "Invalid destination NPI"
	case ESME_RINVSYSTYP:
		return "Invalid system type"
	case ESME_RINVREPFLAG:
		return "Invalid replacement flag"
	case ESME_RINVNUMMSGS:
		return "Invalid number of messages"
	case ESME_RTHROTTLED:
		return "Message rate limit exceeded"
	case ESME_RINVSCHED:
		return "Invalid scheduled delivery time"
	case ESME_RINVEXPIRY:
		return "Invalid validity period"
	case ESME_RINVDFTMSGID:
		return "Invalid or missing predefined message"
	case ESME_RX_T_APPN:
		return "Temporary receiver application error"
	case ESME_RX_P_APPN:
		return "Permanent receiver application error"
	case ESME_RX_R_APPN:
		return "Message rejected by receiver application"
	case ESME_RQUERYFAIL:
		return "Query failed"
	case ESME_RINVOPTPARSTREAM:
		return "Malformed optional parameter stream"
	case ESME_ROPTPARNOTALLWD:
		return "Optional parameter not allowed"
	case ESME_RINVPARLEN:
		return "Invalid parameter length"
	case ESME_RMISSINGOPTPARAM:
		return "Missing optional parameter"
	case ESME_RINVOPTPARAMVAL:
		return "Invalid optional parameter value"
	case ESME_RDELIVERYFAILURE:
		return "Delivery failure"
	case ESME_RUNKNOWNERR:
		return "Unknown error"
	}
	return i.String()
}
