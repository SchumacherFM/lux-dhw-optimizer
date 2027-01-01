package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// modbusClient is a minimal Modbus TCP client supporting the three function
// codes the Luxtronik smart home interface needs. It opens a fresh connection
// per call, like python-luxtronik does, so a restarting controller or a
// dropped connection never leaves stale state behind.
type modbusClient struct {
	addr    string
	unitID  byte
	timeout time.Duration
	txID    uint16
}

const (
	fcReadHoldingRegisters = 0x03
	fcReadInputRegisters   = 0x04
	fcWriteSingleRegister  = 0x06
)

func newModbusClient(host string, port int, unitID byte, timeout time.Duration) *modbusClient {
	return &modbusClient{
		addr:    net.JoinHostPort(host, strconv.Itoa(port)),
		unitID:  unitID,
		timeout: timeout,
	}
}

type modbusException byte

func (e modbusException) Error() string {
	names := map[modbusException]string{
		1: "illegal function", 2: "illegal data address", 3: "illegal data value",
		4: "server device failure", 6: "server device busy",
	}
	if n, ok := names[e]; ok {
		return "modbus exception: " + n
	}
	return fmt.Sprintf("modbus exception 0x%02x", byte(e))
}

func (c *modbusClient) ReadHolding(addr, count uint16) ([]uint16, error) {
	return c.readRegs(fcReadHoldingRegisters, addr, count)
}

func (c *modbusClient) ReadInput(addr, count uint16) ([]uint16, error) {
	return c.readRegs(fcReadInputRegisters, addr, count)
}

func (c *modbusClient) WriteHolding(addr, value uint16) error {
	pdu := make([]byte, 5)
	pdu[0] = fcWriteSingleRegister
	binary.BigEndian.PutUint16(pdu[1:], addr)
	binary.BigEndian.PutUint16(pdu[3:], value)
	resp, err := c.do(pdu)
	if err != nil {
		return err
	}
	// The response echoes the request.
	if len(resp) != 5 || string(resp) != string(pdu) {
		return fmt.Errorf("modbus write 0x06 @%d: unexpected echo % x", addr, resp)
	}
	return nil
}

func (c *modbusClient) readRegs(fc byte, addr, count uint16) ([]uint16, error) {
	if count == 0 || count > 125 {
		return nil, fmt.Errorf("invalid register count %d", count)
	}
	pdu := make([]byte, 5)
	pdu[0] = fc
	binary.BigEndian.PutUint16(pdu[1:], addr)
	binary.BigEndian.PutUint16(pdu[3:], count)
	resp, err := c.do(pdu)
	if err != nil {
		return nil, fmt.Errorf("modbus read 0x%02x @%d: %w", fc, addr, err)
	}
	if len(resp) < 2 || int(resp[1]) != int(count)*2 || len(resp) != 2+int(count)*2 {
		return nil, fmt.Errorf("modbus read 0x%02x @%d: malformed response % x", fc, addr, resp)
	}
	out := make([]uint16, count)
	for i := range out {
		out[i] = binary.BigEndian.Uint16(resp[2+2*i:])
	}
	return out, nil
}

// do sends one request PDU and returns the response PDU.
func (c *modbusClient) do(pdu []byte) ([]byte, error) {
	conn, err := net.DialTimeout("tcp", c.addr, c.timeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		return nil, err
	}

	c.txID++
	req := make([]byte, 7+len(pdu))
	binary.BigEndian.PutUint16(req[0:], c.txID)
	binary.BigEndian.PutUint16(req[2:], 0) // protocol id
	binary.BigEndian.PutUint16(req[4:], uint16(len(pdu)+1))
	req[6] = c.unitID
	copy(req[7:], pdu)
	if _, err := conn.Write(req); err != nil {
		return nil, err
	}

	hdr := make([]byte, 7)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint16(hdr[0:]) != c.txID {
		return nil, errors.New("modbus: transaction id mismatch")
	}
	length := binary.BigEndian.Uint16(hdr[4:])
	if length < 2 || length > 254 {
		return nil, fmt.Errorf("modbus: invalid length %d", length)
	}
	resp := make([]byte, length-1)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return nil, err
	}
	if resp[0] == pdu[0]|0x80 {
		if len(resp) < 2 {
			return nil, errors.New("modbus: truncated exception response")
		}
		return nil, modbusException(resp[1])
	}
	if resp[0] != pdu[0] {
		return nil, fmt.Errorf("modbus: function code mismatch 0x%02x", resp[0])
	}
	return resp, nil
}
