package kinetica

// The entries of a PKCS#12 store, read bag by bag.
//
// A store's certificates are not all trusted: what a store trusts is decided
// entry by entry, from each bag's attributes (see pkcs12EntryCertificates).
// go-pkcs12 reads a store of trusted certificates alone, or of one key, and
// gives the certificates without their attributes; so a store of any other
// shape is read here, its encrypted contents decrypted with the algorithms
// such stores are written with.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/pbkdf2"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math/bits"
	"strconv"
	"strings"
	"unicode/utf16"
)

// The object identifiers of a PKCS#12 store.
var (
	oidPKCS7Data          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidPKCS7EncryptedData = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 6}

	oidPKCS12KeyBag         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 1}
	oidPKCS12ShroudedKeyBag = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 2}
	oidPKCS12CertBag        = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 3}
	oidPKCS12SecretBag      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 5}

	oidPKCS9FriendlyName = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 20}
	oidPKCS9LocalKeyID   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 21}
	// oidTrustedKeyUsage is the attribute that marks a certificate bag as a
	// trusted certificate.
	oidTrustedKeyUsage = asn1.ObjectIdentifier{2, 16, 840, 1, 113894, 746875, 1, 1}

	oidPBEWithSHAAnd3KeyTripleDESCBC = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 1, 3}
	oidPBEWithSHAAnd128BitRC2CBC     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 1, 5}
	oidPBEWithSHAAnd40BitRC2CBC      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 1, 6}
	oidPBES2                         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13}
	oidPBKDF2                        = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 12}
	oidHMACWithSHA1                  = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 7}
	oidHMACWithSHA256                = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 9}
	oidHMACWithSHA384                = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 10}
	oidHMACWithSHA512                = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 11}
	oidAES128CBC                     = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 2}
	oidAES192CBC                     = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 22}
	oidAES256CBC                     = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}
)

// maxPBEIterations bounds the iteration count a store may ask of a key
// derivation, so that a store cannot make reading it take arbitrarily long.
const maxPBEIterations = 5_000_000

// errPKCS12Decryption is contents that did not decrypt: the password is not
// the store's.
var errPKCS12Decryption = errors.New("the encrypted contents of the store did not decrypt")

// The kinds of bag an entry is made from.
const (
	pkcs12KeyBag = iota
	pkcs12CertificateBag
	pkcs12SecretBag
)

// pkcs12Bag is a bag of a store, as far as its entry is concerned.
type pkcs12Bag struct {
	kind int
	// certificate is a certificate bag's certificate, as DER.
	certificate []byte
	// alias is the bag's friendly name, if it has one.
	alias    string
	hasAlias bool
	// keyID is the bag's local key ID, which pairs a key with its
	// certificate, or nil if it has none.
	keyID []byte
	// trusted says a certificate bag is marked as a trusted certificate.
	trusted bool
	// first says the bag is the first of the contents it was read from.
	first bool
}

// The structures of a store.
type (
	pkcs12PFX struct {
		Version  int
		AuthSafe pkcs12ContentInfo
		MacData  asn1.RawValue `asn1:"optional"`
	}
	pkcs12ContentInfo struct {
		ContentType asn1.ObjectIdentifier
		Content     asn1.RawValue `asn1:"tag:0,explicit,optional"`
	}
	pkcs12EncryptedData struct {
		Version int
		Content struct {
			ContentType asn1.ObjectIdentifier
			Algorithm   pkix.AlgorithmIdentifier
			Encrypted   []byte `asn1:"tag:0,optional"`
		}
	}
	pkcs12SafeBag struct {
		ID         asn1.ObjectIdentifier
		Value      asn1.RawValue     `asn1:"tag:0,explicit"`
		Attributes []pkcs12Attribute `asn1:"set,optional"`
	}
	pkcs12Attribute struct {
		ID     asn1.ObjectIdentifier
		Values asn1.RawValue `asn1:"set"`
	}
	pkcs12CertBagValue struct {
		ID   asn1.ObjectIdentifier
		Data []byte `asn1:"tag:0,explicit"`
	}
)

// unmarshalAll decodes the whole of data into out.
func unmarshalAll(data []byte, out any) error {
	rest, err := asn1.Unmarshal(data, out)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return errors.New("trailing data")
	}
	return nil
}

// readPKCS12Bags returns the key, certificate and secret bags of a store, in
// the order they are written, decrypting its encrypted contents with
// password. The keys themselves are not decrypted, and the store's integrity
// is not checked here. Contents that do not decrypt fail with
// errPKCS12Decryption.
func readPKCS12Bags(data []byte, password string) ([]pkcs12Bag, error) {
	var pfx pkcs12PFX
	if err := unmarshalAll(data, &pfx); err != nil {
		return nil, fmt.Errorf("not a PKCS#12 store: %w", err)
	}
	if pfx.Version != 3 {
		return nil, fmt.Errorf("PKCS#12 store of version %d, not 3", pfx.Version)
	}
	if !pfx.AuthSafe.ContentType.Equal(oidPKCS7Data) {
		return nil, errors.New("a PKCS#12 store protected by a public key is not supported")
	}
	var authSafe []byte
	if err := unmarshalAll(pfx.AuthSafe.Content.Bytes, &authSafe); err != nil {
		return nil, fmt.Errorf("not a PKCS#12 store: %w", err)
	}
	var contents []pkcs12ContentInfo
	if err := unmarshalAll(authSafe, &contents); err != nil {
		return nil, fmt.Errorf("not a PKCS#12 store: %w", err)
	}

	var bags []pkcs12Bag
	for _, content := range contents {
		var safeContents []byte
		switch {
		case content.ContentType.Equal(oidPKCS7Data):
			if err := unmarshalAll(content.Content.Bytes, &safeContents); err != nil {
				return nil, fmt.Errorf("invalid PKCS#12 contents: %w", err)
			}
		case content.ContentType.Equal(oidPKCS7EncryptedData):
			var encrypted pkcs12EncryptedData
			if err := unmarshalAll(content.Content.Bytes, &encrypted); err != nil {
				return nil, fmt.Errorf("invalid PKCS#12 encrypted contents: %w", err)
			}
			var err error
			if safeContents, err = pbeDecrypt(encrypted.Content.Algorithm, encrypted.Content.Encrypted, password); err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("a PKCS#12 store protected by a public key is not supported")
		}

		var safeBags []pkcs12SafeBag
		if err := unmarshalAll(safeContents, &safeBags); err != nil {
			// What a wrong password leaves of encrypted contents is not a
			// sequence of bags either
			if content.ContentType.Equal(oidPKCS7EncryptedData) {
				return nil, errPKCS12Decryption
			}
			return nil, fmt.Errorf("invalid PKCS#12 contents: %w", err)
		}
		for i, safeBag := range safeBags {
			bag, ok, err := newPKCS12Bag(safeBag)
			if err != nil {
				return nil, err
			}
			if ok {
				bag.first = i == 0
				bags = append(bags, bag)
			}
		}
	}
	return bags, nil
}

// newPKCS12Bag returns what an entry needs of a bag; ok is false for a bag
// of a kind that makes no entry.
func newPKCS12Bag(safeBag pkcs12SafeBag) (bag pkcs12Bag, ok bool, err error) {
	switch {
	case safeBag.ID.Equal(oidPKCS12KeyBag), safeBag.ID.Equal(oidPKCS12ShroudedKeyBag):
		// A key written in the clear or encrypted with its own password
		bag.kind = pkcs12KeyBag
	case safeBag.ID.Equal(oidPKCS12SecretBag):
		bag.kind = pkcs12SecretBag
	case safeBag.ID.Equal(oidPKCS12CertBag):
		bag.kind = pkcs12CertificateBag
		var value pkcs12CertBagValue
		if err := unmarshalAll(safeBag.Value.Bytes, &value); err != nil {
			return bag, false, fmt.Errorf("invalid PKCS#12 certificate bag: %w", err)
		}
		bag.certificate = value.Data
	default:
		return bag, false, nil
	}

	for _, attribute := range safeBag.Attributes {
		switch {
		case attribute.ID.Equal(oidTrustedKeyUsage):
			bag.trusted = true
		case attribute.ID.Equal(oidPKCS9FriendlyName):
			// A BMPString: big-endian UTF-16
			var name asn1.RawValue
			if _, err := asn1.Unmarshal(attribute.Values.Bytes, &name); err != nil || len(name.Bytes)%2 != 0 {
				return bag, false, errors.New("invalid PKCS#12 friendly name")
			}
			units := make([]uint16, len(name.Bytes)/2)
			for i := range units {
				units[i] = binary.BigEndian.Uint16(name.Bytes[2*i:])
			}
			bag.alias, bag.hasAlias = string(utf16.Decode(units)), true
		case attribute.ID.Equal(oidPKCS9LocalKeyID):
			var keyID []byte
			if _, err := asn1.Unmarshal(attribute.Values.Bytes, &keyID); err != nil {
				return bag, false, errors.New("invalid PKCS#12 local key ID")
			}
			if keyID == nil {
				keyID = []byte{}
			}
			bag.keyID = keyID
		}
	}
	return bag, true, nil
}

// pkcs12EntryCertificates returns the certificate of each entry the bags
// make, as DER: what the store trusts.
//
//   - A certificate bag marked as trusted is an entry of its own.
//   - A key bag is an entry whose certificate is that of the certificate bag
//     paired with it, by local key ID and, failing that, by name: the key's
//     own certificate. The certificates that sign it, written beside it as
//     its chain, are no entries, and are not trusted.
//   - A certificate bag that is not marked as trusted and is paired with no
//     key is no entry.
//
// Entries are named by friendly name, without regard to case, or by a number
// where a bag has none; one written under the name of an earlier one
// replaces it. A key with no local key ID is paired, in a store with no key
// before it, with the certificate that is first in its contents and has
// none either; such a key after another is no entry.
func pkcs12EntryCertificates(bags []pkcs12Bag) [][]byte {
	type entry struct{ certificate []byte }
	type key struct {
		entry *entry
		id    []byte
		alias string
	}
	entries := map[string]*entry{}
	var names []string // of the entries, in the order first written
	unnamed := 0
	put := func(bag pkcs12Bag, e *entry) string {
		alias := bag.alias
		if !bag.hasAlias {
			unnamed++
			alias = strconv.Itoa(unnamed)
		}
		name := strings.ToLower(alias)
		if _, ok := entries[name]; !ok {
			names = append(names, name)
		}
		entries[name] = e
		return alias
	}

	var keys []key
	var candidates []pkcs12Bag // certificate bags not marked as trusted
	keyCount := 0
	for _, bag := range bags {
		switch bag.kind {
		case pkcs12KeyBag:
			keyCount++
			id := bag.keyID
			if id == nil {
				if keyCount != 1 {
					continue
				}
				id = []byte("01")
			}
			e := &entry{}
			keys = append(keys, key{entry: e, id: id, alias: put(bag, e)})
		case pkcs12SecretBag:
			put(bag, &entry{})
		case pkcs12CertificateBag:
			if bag.keyID == nil && keyCount == 1 && bag.first {
				bag.keyID = []byte("01")
			}
			if bag.trusted {
				put(bag, &entry{certificate: bag.certificate})
			} else {
				candidates = append(candidates, bag)
			}
		}
	}

	// Pair each key with its certificate: one of its local key ID and its
	// name at once, or else the last of its local key ID, or else the last
	// of its name.
	for _, k := range keys {
		var byID, byAlias []byte
		for _, candidate := range candidates {
			aliasMatches := candidate.hasAlias && strings.EqualFold(candidate.alias, k.alias)
			if candidate.keyID != nil && bytes.Equal(candidate.keyID, k.id) {
				byID = candidate.certificate
				if aliasMatches {
					break
				}
			} else if aliasMatches {
				byAlias = candidate.certificate
			}
		}
		if byID != nil {
			k.entry.certificate = byID
		} else {
			k.entry.certificate = byAlias
		}
	}

	var certificates [][]byte
	for _, name := range names {
		if certificate := entries[name].certificate; certificate != nil {
			certificates = append(certificates, certificate)
		}
	}
	return certificates
}

// pbeDecrypt decrypts the contents of a store, encrypted from password by
// algorithm: PBES2 with PBKDF2 and AES-CBC, or the PKCS#12 schemes of SHA-1
// with triple DES or RC2.
func pbeDecrypt(algorithm pkix.AlgorithmIdentifier, encrypted []byte, password string) ([]byte, error) {
	var block cipher.Block
	var iv []byte
	var err error
	switch {
	case algorithm.Algorithm.Equal(oidPBES2):
		block, iv, err = pbes2Cipher(algorithm.Parameters.FullBytes, password)
	case algorithm.Algorithm.Equal(oidPBEWithSHAAnd3KeyTripleDESCBC):
		block, iv, err = pkcs12Cipher(algorithm.Parameters.FullBytes, password, 24, des.NewTripleDESCipher)
	case algorithm.Algorithm.Equal(oidPBEWithSHAAnd128BitRC2CBC):
		block, iv, err = pkcs12Cipher(algorithm.Parameters.FullBytes, password, 16, newRC2Cipher)
	case algorithm.Algorithm.Equal(oidPBEWithSHAAnd40BitRC2CBC):
		block, iv, err = pkcs12Cipher(algorithm.Parameters.FullBytes, password, 5, newRC2Cipher)
	default:
		return nil, fmt.Errorf("PKCS#12 contents encrypted with %s are not supported", algorithm.Algorithm)
	}
	if err != nil {
		return nil, err
	}

	size := block.BlockSize()
	if len(encrypted) == 0 || len(encrypted)%size != 0 || len(iv) != size {
		return nil, errors.New("invalid PKCS#12 encrypted contents")
	}
	decrypted := make([]byte, len(encrypted))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(decrypted, encrypted)

	// The padding: n bytes of n
	padding := int(decrypted[len(decrypted)-1])
	if padding == 0 || padding > size {
		return nil, errPKCS12Decryption
	}
	for _, b := range decrypted[len(decrypted)-padding:] {
		if int(b) != padding {
			return nil, errPKCS12Decryption
		}
	}
	return decrypted[:len(decrypted)-padding], nil
}

// pbes2Cipher returns the cipher and IV of PBES2 parameters: a key derived
// from the password's UTF-8 bytes by PBKDF2, for AES in CBC mode.
func pbes2Cipher(parameters []byte, password string) (cipher.Block, []byte, error) {
	var scheme struct {
		KDF        pkix.AlgorithmIdentifier
		Encryption pkix.AlgorithmIdentifier
	}
	if err := unmarshalAll(parameters, &scheme); err != nil {
		return nil, nil, fmt.Errorf("invalid PBES2 parameters: %w", err)
	}
	if !scheme.KDF.Algorithm.Equal(oidPBKDF2) {
		return nil, nil, fmt.Errorf("PBES2 with the key derivation %s is not supported", scheme.KDF.Algorithm)
	}
	var kdf struct {
		Salt       []byte
		Iterations int
		KeyLength  int                      `asn1:"optional"`
		PRF        pkix.AlgorithmIdentifier `asn1:"optional"`
	}
	if err := unmarshalAll(scheme.KDF.Parameters.FullBytes, &kdf); err != nil {
		return nil, nil, fmt.Errorf("invalid PBKDF2 parameters: %w", err)
	}
	if kdf.Iterations < 1 || kdf.Iterations > maxPBEIterations {
		return nil, nil, fmt.Errorf("invalid PBKDF2 iteration count %d", kdf.Iterations)
	}

	var prf func() hash.Hash
	switch {
	case len(kdf.PRF.Algorithm) == 0, kdf.PRF.Algorithm.Equal(oidHMACWithSHA1):
		prf = sha1.New
	case kdf.PRF.Algorithm.Equal(oidHMACWithSHA256):
		prf = sha256.New
	case kdf.PRF.Algorithm.Equal(oidHMACWithSHA384):
		prf = sha512.New384
	case kdf.PRF.Algorithm.Equal(oidHMACWithSHA512):
		prf = sha512.New
	default:
		return nil, nil, fmt.Errorf("PBKDF2 with %s is not supported", kdf.PRF.Algorithm)
	}
	var keyLength int
	switch {
	case scheme.Encryption.Algorithm.Equal(oidAES128CBC):
		keyLength = 16
	case scheme.Encryption.Algorithm.Equal(oidAES192CBC):
		keyLength = 24
	case scheme.Encryption.Algorithm.Equal(oidAES256CBC):
		keyLength = 32
	default:
		return nil, nil, fmt.Errorf("PBES2 with the cipher %s is not supported", scheme.Encryption.Algorithm)
	}

	derived, err := pbkdf2.Key(prf, password, kdf.Salt, kdf.Iterations, keyLength)
	if err != nil {
		return nil, nil, err
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, nil, err
	}
	var iv []byte
	if err := unmarshalAll(scheme.Encryption.Parameters.FullBytes, &iv); err != nil {
		return nil, nil, fmt.Errorf("invalid PBES2 parameters: %w", err)
	}
	return block, iv, nil
}

// pkcs12Cipher returns the cipher and IV of a PKCS#12 scheme's parameters:
// a key of keyLength bytes and an IV of 8, each derived with SHA-1 from the
// password as big-endian UTF-16 with a terminating zero.
func pkcs12Cipher(parameters []byte, password string, keyLength int,
	newCipher func([]byte) (cipher.Block, error)) (cipher.Block, []byte, error) {
	var pbe struct {
		Salt       []byte
		Iterations int
	}
	if err := unmarshalAll(parameters, &pbe); err != nil {
		return nil, nil, fmt.Errorf("invalid PKCS#12 encryption parameters: %w", err)
	}
	if pbe.Iterations < 1 || pbe.Iterations > maxPBEIterations {
		return nil, nil, fmt.Errorf("invalid PKCS#12 iteration count %d", pbe.Iterations)
	}
	units := utf16.Encode([]rune(password))
	encoded := make([]byte, 0, 2*len(units)+2)
	for _, unit := range units {
		encoded = append(encoded, byte(unit>>8), byte(unit))
	}
	encoded = append(encoded, 0, 0)

	const keyMaterial, ivMaterial = 1, 2
	block, err := newCipher(pkcs12DeriveSHA1(encoded, pbe.Salt, pbe.Iterations, keyMaterial, keyLength))
	if err != nil {
		return nil, nil, err
	}
	return block, pkcs12DeriveSHA1(encoded, pbe.Salt, pbe.Iterations, ivMaterial, 8), nil
}

// pkcs12DeriveSHA1 derives size bytes from a password and a salt as PKCS#12
// does, with SHA-1 (RFC 7292, appendix B.2). purpose is 1 for key material
// and 2 for an IV.
func pkcs12DeriveSHA1(password, salt []byte, iterations int, purpose byte, size int) []byte {
	const hashSize, blockSize = sha1.Size, sha1.BlockSize

	// Each of the salt and the password, repeated to a whole number of blocks
	filled := func(pattern []byte) []byte {
		if len(pattern) == 0 {
			return nil
		}
		out := make([]byte, blockSize*((len(pattern)+blockSize-1)/blockSize))
		for i := range out {
			out[i] = pattern[i%len(pattern)]
		}
		return out
	}
	input := append(filled(salt), filled(password)...)
	diversifier := bytes.Repeat([]byte{purpose}, blockSize)

	var derived []byte
	for {
		digest := sha1.Sum(append(append([]byte(nil), diversifier...), input...))
		for i := 1; i < iterations; i++ {
			digest = sha1.Sum(digest[:])
		}
		derived = append(derived, digest[:]...)
		if len(derived) >= size {
			return derived[:size]
		}

		// Each block of the input becomes itself plus the digest, repeated
		// to a block, plus one
		var addend [blockSize]byte
		for i := range addend {
			addend[i] = digest[i%hashSize]
		}
		for start := 0; start < len(input); start += blockSize {
			carry := uint(1)
			for i := blockSize - 1; i >= 0; i-- {
				sum := uint(input[start+i]) + uint(addend[i]) + carry
				input[start+i] = byte(sum)
				carry = sum >> 8
			}
		}
	}
}

// rc2Cipher is the RC2 block cipher (RFC 2268), which older stores encrypt
// their certificates with. It only decrypts.
type rc2Cipher struct {
	key [64]uint16
}

// rc2PiTable is the cipher's table of the digits of pi.
var rc2PiTable = [256]byte{
	0xd9, 0x78, 0xf9, 0xc4, 0x19, 0xdd, 0xb5, 0xed, 0x28, 0xe9, 0xfd, 0x79, 0x4a, 0xa0, 0xd8, 0x9d,
	0xc6, 0x7e, 0x37, 0x83, 0x2b, 0x76, 0x53, 0x8e, 0x62, 0x4c, 0x64, 0x88, 0x44, 0x8b, 0xfb, 0xa2,
	0x17, 0x9a, 0x59, 0xf5, 0x87, 0xb3, 0x4f, 0x13, 0x61, 0x45, 0x6d, 0x8d, 0x09, 0x81, 0x7d, 0x32,
	0xbd, 0x8f, 0x40, 0xeb, 0x86, 0xb7, 0x7b, 0x0b, 0xf0, 0x95, 0x21, 0x22, 0x5c, 0x6b, 0x4e, 0x82,
	0x54, 0xd6, 0x65, 0x93, 0xce, 0x60, 0xb2, 0x1c, 0x73, 0x56, 0xc0, 0x14, 0xa7, 0x8c, 0xf1, 0xdc,
	0x12, 0x75, 0xca, 0x1f, 0x3b, 0xbe, 0xe4, 0xd1, 0x42, 0x3d, 0xd4, 0x30, 0xa3, 0x3c, 0xb6, 0x26,
	0x6f, 0xbf, 0x0e, 0xda, 0x46, 0x69, 0x07, 0x57, 0x27, 0xf2, 0x1d, 0x9b, 0xbc, 0x94, 0x43, 0x03,
	0xf8, 0x11, 0xc7, 0xf6, 0x90, 0xef, 0x3e, 0xe7, 0x06, 0xc3, 0xd5, 0x2f, 0xc8, 0x66, 0x1e, 0xd7,
	0x08, 0xe8, 0xea, 0xde, 0x80, 0x52, 0xee, 0xf7, 0x84, 0xaa, 0x72, 0xac, 0x35, 0x4d, 0x6a, 0x2a,
	0x96, 0x1a, 0xd2, 0x71, 0x5a, 0x15, 0x49, 0x74, 0x4b, 0x9f, 0xd0, 0x5e, 0x04, 0x18, 0xa4, 0xec,
	0xc2, 0xe0, 0x41, 0x6e, 0x0f, 0x51, 0xcb, 0xcc, 0x24, 0x91, 0xaf, 0x50, 0xa1, 0xf4, 0x70, 0x39,
	0x99, 0x7c, 0x3a, 0x85, 0x23, 0xb8, 0xb4, 0x7a, 0xfc, 0x02, 0x36, 0x5b, 0x25, 0x55, 0x97, 0x31,
	0x2d, 0x5d, 0xfa, 0x98, 0xe3, 0x8a, 0x92, 0xae, 0x05, 0xdf, 0x29, 0x10, 0x67, 0x6c, 0xba, 0xc9,
	0xd3, 0x00, 0xe6, 0xcf, 0xe1, 0x9e, 0xa8, 0x2c, 0x63, 0x16, 0x01, 0x3f, 0x58, 0xe2, 0x89, 0xa9,
	0x0d, 0x38, 0x34, 0x1b, 0xab, 0x33, 0xff, 0xb0, 0xbb, 0x48, 0x0c, 0x5f, 0xb9, 0xb1, 0xcd, 0x2e,
	0xc5, 0xf3, 0xdb, 0x47, 0xe5, 0xa5, 0x9c, 0x77, 0x0a, 0xa6, 0x20, 0x68, 0xfe, 0x7f, 0xc1, 0xad,
}

// newRC2Cipher returns the cipher of key, whose every bit is effective.
func newRC2Cipher(key []byte) (cipher.Block, error) {
	if len(key) < 1 || len(key) > 128 {
		return nil, errors.New("invalid RC2 key length " + strconv.Itoa(len(key)))
	}
	var expanded [128]byte
	copy(expanded[:], key)
	for i := len(key); i < 128; i++ {
		expanded[i] = rc2PiTable[expanded[i-1]+expanded[i-len(key)]]
	}
	// With every bit of the key effective, the mask of the reduction to the
	// effective length is all ones
	expanded[128-len(key)] = rc2PiTable[expanded[128-len(key)]]
	for i := 127 - len(key); i >= 0; i-- {
		expanded[i] = rc2PiTable[expanded[i+1]^expanded[i+len(key)]]
	}
	c := &rc2Cipher{}
	for i := range c.key {
		c.key[i] = binary.LittleEndian.Uint16(expanded[2*i:])
	}
	return c, nil
}

// BlockSize returns the cipher's block size, 8 bytes.
func (c *rc2Cipher) BlockSize() int { return 8 }

// Encrypt is not implemented: the cipher is only read with.
func (c *rc2Cipher) Encrypt(dst, src []byte) { panic("kinetica: RC2 encryption is not implemented") }

// Decrypt decrypts one block: the mixing and mashing rounds of encryption,
// undone in reverse.
func (c *rc2Cipher) Decrypt(dst, src []byte) {
	var r [4]uint16
	for i := range r {
		r[i] = binary.LittleEndian.Uint16(src[2*i:])
	}
	rotations := [4]int{1, 2, 3, 5}
	next := 63
	mix := func(rounds int) {
		for ; rounds > 0; rounds-- {
			for i := 3; i >= 0; i-- {
				r[i] = bits.RotateLeft16(r[i], -rotations[i])
				r[i] -= c.key[next] + (r[(i+3)%4] & r[(i+2)%4]) + (^r[(i+3)%4] & r[(i+1)%4])
				next--
			}
		}
	}
	mash := func() {
		for i := 3; i >= 0; i-- {
			r[i] -= c.key[r[(i+3)%4]&63]
		}
	}
	mix(5)
	mash()
	mix(6)
	mash()
	mix(5)
	for i := range r {
		binary.LittleEndian.PutUint16(dst[2*i:], r[i])
	}
}
