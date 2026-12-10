/**
 * @sdn/xtce - XTCE to JSON Schema / FlatBuffer Converter
 *
 * Converts XTCE (XML Telemetry/Command Exchange) documents to JSON Schema
 * with x-flatbuffer annotations for FlatBuffer mapping.
 *
 * CCSDS 660.1-G-2 Standard Compliance
 *
 * @example
 * ```typescript
 * import { convertXTCE, convertXTCEToJsonSchema, convertXTCEToFlatBuffer } from '@sdn/xtce';
 *
 * // Full conversion
 * const result = convertXTCE(xtceXml, { namespace: 'MySpacecraft' });
 * console.log(result.jsonSchema);
 * console.log(result.flatBufferSchema);
 *
 * // JSON Schema only
 * const jsonSchema = convertXTCEToJsonSchema(xtceXml);
 *
 * // FlatBuffer schema only
 * const fbsSchema = convertXTCEToFlatBuffer(xtceXml);
 * ```
 */

// Parser exports
export {
  XTCEParser,
  parseXTCE,
  flattenParameterTypes,
  flattenParameters,
  type ParsedXTCE,
  type ParameterTypeInfo,
} from './parser.js';

// JSON Schema generator exports
export {
  generateJsonSchema,
  generateTelemetrySchema,
  generateCommandSchema,
} from './json-schema-generator.js';

// FlatBuffer generator exports
export {
  generateFlatBufferSchema,
  serializeFlatBufferSchema,
  generateFlatBufferSchemaString,
} from './flatbuffer-generator.js';

// Converter exports
export {
  convertXTCE,
  convertXTCEToJsonSchema,
  convertXTCEToFlatBuffer,
  validateAgainstSchema,
  getConversionSummary,
} from './converter.js';

// FSW Authoring Kit exports (CAP-326)
export {
  scaffoldFswModule,
  inspectFswModule,
  validateFswModule,
  buildFswSmokeReceipt,
  type FswScaffoldOptions,
  type FswFileRecord,
  type FswScaffoldResult,
  type FswManifest,
  type FswManifestMethod,
  type FswManifestPort,
  type FswManifestPortType,
  type FswInspectionReport,
  type FswValidationResult,
  type FswSmokeReceipt,
} from './fsw-authoring-kit.js';

// NASA cFS 7.0.1 Software Bus CCSDS 133.0-B-2 UDP Bridge exports (CAP-339)
export {
  CCSDS_PRIMARY_HEADER_BYTES,
  CFS_SECONDARY_HEADER_BYTES,
  CFS_TOTAL_HEADER_BYTES,
  CFS_CHECKSUM_BYTE_OFFSET,
  CFS_MAX_PAYLOAD_BYTES,
  CFS_SDS_TAG,
  computeCfsChecksum,
  verifyCfsChecksum,
  encodeCcsdsCfsPacket,
  decodeCcsdsCfsPacket,
  frameSdsForCfs,
  unframeSdsFromCfs,
  CfsUdpBridge,
  type CfsPacketType,
  type CfsSequenceFlags,
  type CfsSdsFormat,
  type CfsSpacePacketInput,
  type DecodedCfsSpacePacket,
  type CfsSdsFrameInput,
  type CfsReceivedPacketEvent,
  type CfsUdpBridgeStats,
} from './cfs-sbn-bridge.js';

// Yamcs XTCE Operations Gateway exports (CAP-340)
export {
  hashOperatorToken,
  encodeXtceCommandFrame,
  createCommandPolicyFromXtce,
  YamcsOpsGateway,
  type YamcsArgType,
  type YamcsArgumentRule,
  type YamcsAllowedCommandRule,
  type YamcsOperatorCredential,
  type YamcsAdmissionPolicy,
  type YamcsCommandRequest,
  type YamcsDecisionStatus,
  type YamcsLedgerEntry,
  type YamcsCommandDecision,
  type YamcsGatewayOptions,
} from './yamcs-ops-gateway.js';

// Type exports
export type {
  // XTCE types
  XTCEDocument,
  XTCESpaceSystem,
  XTCETelemetryMetaData,
  XTCECommandMetaData,
  XTCEParameterTypeSet,
  XTCEParameterSet,
  XTCEParameter,
  XTCEArgument,
  XTCEIntegerParameterType,
  XTCEFloatParameterType,
  XTCEStringParameterType,
  XTCEEnumeratedParameterType,
  XTCEBooleanParameterType,
  XTCEAbsoluteTimeParameterType,
  XTCEArrayParameterType,
  XTCEBinaryParameterType,
  XTCESequenceContainer,
  XTCEMetaCommand,

  // Output types
  JSONSchema,
  JSONSchemaProperty,
  FlatBufferSchema,
  FlatBufferTable,
  FlatBufferField,
  FlatBufferEnum,
  ConversionResult,
  ConversionOptions,
} from './types.js';
