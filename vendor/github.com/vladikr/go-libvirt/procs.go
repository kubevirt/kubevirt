package libvirt

// Procedure numbers from the libvirt remote protocol. Only the calls
// virt-launcher makes are listed.
const (
	procConnectOpen                        uint32 = 1
	procConnectClose                       uint32 = 2
	procConnectGetVersion                  uint32 = 4
	procNodeGetInfo                        uint32 = 6
	procDomainGetXMLDesc                   uint32 = 14
	procDomainGetInfo                      uint32 = 16
	procDomainLookupByName                 uint32 = 23
	procDomainReboot                       uint32 = 27
	procDomainResume                       uint32 = 28
	procDomainSuspend                      uint32 = 34
	procAuthList                           uint32 = 66
	procDomainMemoryStats                  uint32 = 159
	procDomainAttachDeviceFlags            uint32 = 160
	procDomainDetachDeviceFlags            uint32 = 161
	procDomainGetJobInfo                   uint32 = 163
	procDomainAbortJob                     uint32 = 164
	procDomainMigrateSetMaxDowntime        uint32 = 166
	procDomainUpdateDeviceFlags            uint32 = 174
	procDomainSnapshotCreateXML            uint32 = 185
	procDomainGetBlockInfo                 uint32 = 194
	procDomainCreateWithFlags              uint32 = 196
	procDomainSetVcpusFlags                uint32 = 199
	procDomainScreenshot                   uint32 = 211
	procDomainGetState                     uint32 = 212
	procDomainPinVcpuFlags                 uint32 = 225
	procDomainGetVcpuPinInfo               uint32 = 230
	procDomainUndefineFlags                uint32 = 231
	procDomainDestroyFlags                 uint32 = 234
	procDomainBlockJobAbort                uint32 = 237
	procDomainGetBlockJobInfo              uint32 = 238
	procDomainReset                        uint32 = 245
	procDomainBlockResize                  uint32 = 251
	procDomainShutdownFlags                uint32 = 258
	procDomainGetDiskErrors                uint32 = 263
	procConnectListAllDomains              uint32 = 273
	procDomainPinEmulator                  uint32 = 279
	procDomainBlockCommit                  uint32 = 290
	procDomainGetJobStats                  uint32 = 298
	procDomainMigratePerform3Params        uint32 = 305
	procConnectDomainEventCallbackRegister uint32 = 316
	procDomainEventCallbackLifecycle       uint32 = 318
	procDomainEventCallbackReboot          uint32 = 319
	procDomainCoreDumpWithFormat           uint32 = 334
	procDomainFsfreeze                     uint32 = 335
	procDomainFsthaw                       uint32 = 336
	procDomainSetTime                      uint32 = 338
	procDomainEventBlockJob2               uint32 = 339
	procConnectGetAllDomainStats           uint32 = 344
	procDomainEventCallbackAgentLifecycle  uint32 = 348
	procDomainDefineXMLFlags               uint32 = 350
	procDomainEventCallbackDeviceAdded     uint32 = 354
	procDomainSetUserPassword              uint32 = 357
	procDomainEventCallbackMigrationIter   uint32 = 359
	procDomainEventCallbackJobCompleted    uint32 = 363
	procDomainMigrateStartPostCopy         uint32 = 364
	procNodeGetSevInfo                     uint32 = 395
	procDomainGetLaunchSecurityInfo        uint32 = 396
	procDomainCheckpointCreateXML          uint32 = 411
	procDomainGetGuestInfo                 uint32 = 418
	procDomainBackupBegin                  uint32 = 421
	procDomainAuthorizedSSHKeysSet         uint32 = 425
	procDomainStartDirtyRateCalc           uint32 = 427
	procDomainEventMemoryDeviceSizeChange  uint32 = 438
	procDomainSetLaunchSecurityState       uint32 = 439
	procDomainFdAssociate                  uint32 = 443
	procDomainEventCallbackDeviceRemoved   uint32 = 333
)

// Event IDs passed to the callback registration procedure.
const (
	EventLifecycle              int32 = 0
	EventReboot                 int32 = 1
	EventDeviceRemoved          int32 = 15
	EventBlockJob2              int32 = 16
	EventAgentLifecycle         int32 = 18
	EventDeviceAdded            int32 = 19
	EventMigrationIteration     int32 = 20
	EventJobCompleted           int32 = 21
	EventMemoryDeviceSizeChange int32 = 26
)
