// Public Cocoa/WebKit adapter. No arbitrary-path or general URL-fetch bridge.
// This file uses manual reference counting, matching the host's native wrapper.
#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <CommonCrypto/CommonDigest.h>
#import <objc/runtime.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <dispatch/dispatch.h>

static NSString *const MDXPackageHandler = @"mdxPackageSave";
static char MDXPackageOwnerKey;
static const NSUInteger MDXConfirmedReceiptLimit = 16;

// The only files this bridge saves: an explicit allow-list, never a free
// extension or a path from the page. A request's file name selects its kind by
// extension; the kind fixes the save panel's type, the staged name inside the
// private stage and the byte bounds the request and the downloaded file must
// keep. The page keeps the same list: SAVE_KINDS in js/ui/package-save.js.
typedef struct {
  const char *extension; // lowercase, without the dot
  const char *staged;    // the payload's name inside the private 0700 stage
  long long minimum, maximum;
} MDXSaveKind;

static const MDXSaveKind MDXSaveKinds[] = {
  // A package; an empty ZIP is 22 bytes.
  {"qbox", "payload.qbox", 22, 100LL << 20},
  // A secrets transfer file, multidex-secrets-transfer-v1: at most 4 MiB
  // (maxTransferFileBytes in internal/api/secret_transfer.go).
  {"mdxsecrets", "payload.mdxsecrets", 1, 4LL << 20},
};

static const MDXSaveKind *MDXSaveKindForName(id value) {
  if (![value isKindOfClass:NSString.class]) return NULL;
  NSString *extension = [(NSString *)value pathExtension].lowercaseString;
  for (size_t i = 0; i < sizeof MDXSaveKinds / sizeof MDXSaveKinds[0]; i++)
    if ([extension isEqualToString:@(MDXSaveKinds[i].extension)]) return &MDXSaveKinds[i];
  return NULL;
}

static BOOL MDXValidPackageID(id value) {
  if (![value isKindOfClass:NSString.class]) return NO;
  NSString *identifier = value;
  NSCharacterSet *invalid = [NSCharacterSet characterSetWithCharactersInString:@"abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"].invertedSet;
  return identifier.length >= 8 && identifier.length <= 80 && [identifier rangeOfCharacterFromSet:invalid].location == NSNotFound;
}

static BOOL MDXSameFile(struct stat a, struct stat b) {
  return a.st_dev == b.st_dev && a.st_ino == b.st_ino;
}

@interface MDXPackageTransaction : NSObject {
@public
  NSDictionary *request;
  const MDXSaveKind *kind; // from the request's validated file name; static, never owned
  WKDownload *download;
  NSSavePanel *panel;
  NSTimer *timer;
  void (^destinationCompletion)(NSURL *);
  NSUInteger generation;
  BOOL policyMatched, destinationCalled, terminal, verifying, cancelled, stageCreated, stageRemoved;
  atomic_bool stopRequested, workerFinished;
  BOOL selectionCompleted, preparing, preparationCleanupScheduled;
  dispatch_queue_t preparationQueue;
  dispatch_semaphore_t preparationBarrier;
  atomic_bool preparationCleanupConsumed, preparationCleanupOkay;
  NSString *preparationTerminalState, *preparationTerminalCode;
  dispatch_semaphore_t workerBarrier, cleanupBarrier;
  atomic_bool cleanupOkay, cleanupStarted, cleanupFinished;
  int parentFD, stageFD, verifiedFD;
  struct stat parentIdentity, stageIdentity, verifiedIdentity;
  NSString *parentPath, *stageName, *stagePath, *finalName, *phase;
}
- (BOOL)prepareDestination:(NSURL *)destination;
- (NSString *)verifyDownloadedBytes;
- (NSString *)commitVerifiedBytes;
- (BOOL)cleanupOwnedStage;
- (void)consumeDestination:(NSURL *)destination;
@end

@implementation MDXPackageTransaction
- (instancetype)init {
  self = [super init];
  if (self) {
    parentFD = -1; stageFD = -1; verifiedFD = -1;
    atomic_init(&stopRequested, false); atomic_init(&workerFinished, false);
    preparationQueue = dispatch_queue_create("com.multidex.package-preparation", DISPATCH_QUEUE_SERIAL);
    preparationBarrier = dispatch_semaphore_create(0);
    atomic_init(&preparationCleanupConsumed, false); atomic_init(&preparationCleanupOkay, false);
    workerBarrier = dispatch_semaphore_create(0);
    cleanupBarrier = dispatch_semaphore_create(0); atomic_init(&cleanupOkay, false);
    atomic_init(&cleanupStarted, false); atomic_init(&cleanupFinished, false);
  }
  return self;
}
- (BOOL)prepareDestination:(NSURL *)destination {
  NSAssert(!NSThread.isMainThread, @"package destination IO must not run on main");
  if (atomic_load_explicit(&stopRequested, memory_order_acquire)) return NO;
  if (!kind || !destination.isFileURL || !destination.lastPathComponent.length) return NO;
  parentPath = [destination.URLByDeletingLastPathComponent.path copy];
  finalName = [destination.lastPathComponent copy];
  // The chosen name keeps the request's kind: a secrets file never lands as a
  // package and a package never as anything else.
  if (![finalName.pathExtension.lowercaseString isEqualToString:@(kind->extension)]) return NO;
  parentFD = open(parentPath.fileSystemRepresentation, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
  if (parentFD < 0 || fstat(parentFD, &parentIdentity)) return NO;
  if (atomic_load_explicit(&stopRequested, memory_order_acquire)) return NO;
  struct stat existing;
  if (fstatat(parentFD, finalName.fileSystemRepresentation, &existing, AT_SYMLINK_NOFOLLOW) == 0 || errno != ENOENT) return NO;
  if (atomic_load_explicit(&stopRequested, memory_order_acquire)) return NO;
  stageName = [[@".multidex-export-" stringByAppendingString:NSUUID.UUID.UUIDString] copy];
  if (mkdirat(parentFD, stageName.fileSystemRepresentation, 0700)) return NO;
  stageCreated = YES;
  // Capture identity before honoring cancellation. If this fails, cleanup is
  // unknown; never remove a directory using its name alone.
  stageFD = openat(parentFD, stageName.fileSystemRepresentation, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
  if (stageFD < 0 || fstat(stageFD, &stageIdentity)) return NO;
  if (atomic_load_explicit(&stopRequested, memory_order_acquire)) return NO;
  stagePath = [[parentPath stringByAppendingPathComponent:stageName] copy];
  struct stat pathIdentity;
  return lstat(stagePath.fileSystemRepresentation, &pathIdentity) == 0 && MDXSameFile(pathIdentity, stageIdentity);
}
// Worker-thread only. Keep the verified handle open through the UI-thread commit.
- (NSString *)verifyDownloadedBytes {
  if (atomic_load_explicit(&stopRequested, memory_order_acquire)) return @"cancelled";
  if (!kind) return @"file_unavailable";
  verifiedFD = openat(stageFD, kind->staged, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
  if (verifiedFD < 0 || fstat(verifiedFD, &verifiedIdentity) || !S_ISREG(verifiedIdentity.st_mode) || verifiedIdentity.st_nlink != 1) return @"file_unavailable";
  long long expected = [request[@"bytes"] longLongValue];
  if (verifiedIdentity.st_size != expected || expected < kind->minimum || expected > kind->maximum) return @"size_mismatch";
  CC_SHA256_CTX hash;
  CC_SHA256_Init(&hash);
  unsigned char buffer[65536];
  long long count = 0;
  for (;;) {
    if (atomic_load_explicit(&stopRequested, memory_order_acquire)) return @"cancelled";
    ssize_t n = read(verifiedFD, buffer, sizeof buffer);
    if (n < 0 && errno == EINTR) continue;
    if (n < 0) return @"file_read_failed";
    if (n == 0) break;
    count += n;
    if (count > expected) return @"size_mismatch";
    CC_SHA256_Update(&hash, buffer, (CC_LONG)n);
  }
  unsigned char digest[CC_SHA256_DIGEST_LENGTH];
  CC_SHA256_Final(digest, &hash);
  NSMutableString *hex = [NSMutableString stringWithCapacity:64];
  for (NSUInteger i = 0; i < sizeof digest; i++) [hex appendFormat:@"%02x", digest[i]];
  struct stat after, linked;
  if (fstat(verifiedFD, &after) || fstatat(stageFD, kind->staged, &linked, AT_SYMLINK_NOFOLLOW) ||
      !MDXSameFile(after, verifiedIdentity) || !MDXSameFile(after, linked) || count != expected ||
      after.st_nlink != 1 || after.st_size != expected || after.st_mtimespec.tv_sec != verifiedIdentity.st_mtimespec.tv_sec ||
      after.st_mtimespec.tv_nsec != verifiedIdentity.st_mtimespec.tv_nsec) return @"file_changed";
  if (![hex isEqualToString:request[@"sha256"]]) return @"digest_mismatch";
  if (fsync(verifiedFD)) return @"file_sync_failed";
  return nil;
}
// UI thread serializes cancellation and final commit. Never replace an existing file.
- (NSString *)commitVerifiedBytes {
  if (cancelled || verifiedFD < 0 || !kind) return @"cancelled";
  struct stat parentNow, fileNow, linked;
  if (lstat(parentPath.fileSystemRepresentation, &parentNow) || !MDXSameFile(parentNow, parentIdentity) ||
      fstat(verifiedFD, &fileNow) || fstatat(stageFD, kind->staged, &linked, AT_SYMLINK_NOFOLLOW) ||
      !MDXSameFile(fileNow, verifiedIdentity) || !MDXSameFile(fileNow, linked) ||
      fileNow.st_nlink != 1 || fileNow.st_size != verifiedIdentity.st_size || fileNow.st_mtimespec.tv_sec != verifiedIdentity.st_mtimespec.tv_sec ||
      fileNow.st_mtimespec.tv_nsec != verifiedIdentity.st_mtimespec.tv_nsec) return @"destination_changed";
  if (renameatx_np(stageFD, kind->staged, parentFD, finalName.fileSystemRepresentation, RENAME_EXCL))
    return errno == EEXIST ? @"destination_exists" : @"commit_failed";
  // Once renamed, uncertainty must never be reported as a safe-to-retry failure.
  if (fstatat(parentFD, finalName.fileSystemRepresentation, &linked, AT_SYMLINK_NOFOLLOW) ||
      !MDXSameFile(fileNow, linked) || fsync(parentFD)) return @"commit_unconfirmed";
  return nil;
}
- (BOOL)cleanupOwnedStage {
  if (!stageCreated || stageRemoved) return YES;
  if (parentFD < 0 || stageFD < 0 || !stageName || !kind) return NO;
  struct stat linked;
  // Only this private 0700 directory is our owned download namespace. At a
  // terminal callback capture the partial identity; never remove a symlink,
  // substituted inode, unexpected entry, or an unverified directory path.
  if (verifiedFD < 0) {
    int partial = openat(stageFD, kind->staged, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    struct stat identity;
    if (partial >= 0 && fstat(partial, &identity) == 0 && S_ISREG(identity.st_mode) && identity.st_nlink == 1) {
      verifiedFD = partial; verifiedIdentity = identity;
    } else if (partial >= 0) close(partial);
  }
  if (fstatat(stageFD, kind->staged, &linked, AT_SYMLINK_NOFOLLOW) == 0) {
    if (verifiedFD < 0 || !MDXSameFile(linked, verifiedIdentity) || unlinkat(stageFD, kind->staged, 0)) return NO;
  } else if (errno != ENOENT) return NO;
  if (fstatat(parentFD, stageName.fileSystemRepresentation, &linked, AT_SYMLINK_NOFOLLOW) == 0) {
    if (!MDXSameFile(linked, stageIdentity) || unlinkat(parentFD, stageName.fileSystemRepresentation, AT_REMOVEDIR)) return NO;
    stageRemoved = YES; return YES;
  }
  // A vanished pathname alone is not proof: the owned directory might have
  // been moved. Only the unlinked identity proves it no longer has a path.
  if (errno == ENOENT && fstat(stageFD, &linked) == 0 && linked.st_nlink == 0) { stageRemoved = YES; return YES; }
  return NO;
}
- (void)consumeDestination:(NSURL *)destination {
  void (^completion)(NSURL *) = destinationCompletion;
  destinationCompletion = nil; // detach BEFORE reentrant WebKit callbacks
  if (completion) { completion(destination); [completion release]; }
}
- (void)dealloc {
  NSAssert(destinationCompletion == nil, @"destination completion must be consumed before release");
  [timer invalidate]; [timer release]; [panel release]; [download release];
  // A consumed worker outcome, even NO, must not retry blocked IO on main.
  if (!atomic_load_explicit(&preparationCleanupConsumed, memory_order_acquire)) [self cleanupOwnedStage];
  if (verifiedFD >= 0) close(verifiedFD);
  if (stageFD >= 0) close(stageFD);
  if (parentFD >= 0) close(parentFD);
  dispatch_release(workerBarrier); dispatch_release(cleanupBarrier);
  dispatch_release(preparationBarrier); dispatch_release(preparationQueue);
  [preparationTerminalState release]; [preparationTerminalCode release];
  [request release]; [parentPath release]; [stageName release]; [stagePath release]; [finalName release]; [phase release];
  [super dealloc];
}
@end

@interface MDXPackageOwner : NSObject <WKNavigationDelegate, WKDownloadDelegate, WKScriptMessageHandler> {
  WKWebView *_view; // Retained independently until close; engine may clear its handle first.
  NSWindow *_window;
  BOOL _handlerAttached;
  NSURL *_origin;
  NSString *_originString;
  MDXPackageTransaction *_pending;
  NSUInteger _generation;
  BOOL _closed, _cleanupConfirmed;
  NSMutableDictionary *_receipts; // immutable metadata only; never transaction/file handles
  NSMutableArray *_confirmedReceiptIDs;
  NSString *_unconfirmedID; // terminal uncertainty is not authority for another Save
  NSUInteger _receiptSequence;
}
- (instancetype)initWithView:(WKWebView *)view origin:(NSString *)origin;
- (BOOL)close;
- (BOOL)attach;
- (NSDictionary *)receiptForID:(NSString *)identifier;
- (NSDictionary *)recordReceipt:(MDXPackageTransaction *)transaction state:(NSString *)state code:(NSString *)code;
- (void)setPhase:(NSString *)phase transaction:(MDXPackageTransaction *)transaction;
- (void)finishPreparation:(MDXPackageTransaction *)transaction state:(NSString *)state code:(NSString *)code;
- (void)completeDestinationSelection:(MDXPackageTransaction *)transaction result:(NSModalResponse)result destination:(NSURL *)destination;
@end

@implementation MDXPackageOwner
- (instancetype)initWithView:(WKWebView *)view origin:(NSString *)origin {
  self = [super init];
  if (self) {
    _cleanupConfirmed = YES;
    _receipts = [[NSMutableDictionary alloc] init];
    _confirmedReceiptIDs = [[NSMutableArray alloc] init];
    _view = [view retain]; _window = [view.window retain];
    _originString = [origin copy]; _origin = [[NSURL URLWithString:origin] retain];
  }
  return self;
}
- (BOOL)attach {
  if (!_window) return NO;
  @try {
    [_view.configuration.userContentController addScriptMessageHandler:self name:MDXPackageHandler];
    _handlerAttached = YES;
    _view.navigationDelegate = self;
    objc_setAssociatedObject(_view, &MDXPackageOwnerKey, self, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
    [[NSNotificationCenter defaultCenter] addObserver:self selector:@selector(windowWillClose:)
                                                name:NSWindowWillCloseNotification object:_window];
    return YES;
  } @catch (NSException *exception) {
    (void)exception;
    [self close]; // only removes a handler whose registration actually succeeded
    return NO;
  }
}
- (void)windowWillClose:(NSNotification *)notification {
  if (notification.object == _window) [self close];
}
- (BOOL)trustedFrame:(WKFrameInfo *)frame {
  WKSecurityOrigin *origin = frame.securityOrigin;
  return frame.isMainFrame && [origin.protocol isEqualToString:_origin.scheme] &&
    [origin.host isEqualToString:_origin.host] && origin.port == _origin.port.integerValue;
}
- (BOOL)currentPage {
  NSURL *url = _view.URL;
  return !_closed && _view && [url.scheme isEqualToString:_origin.scheme] &&
    [url.host isEqualToString:_origin.host] && url.port.integerValue == _origin.port.integerValue;
}
// Main-thread metadata snapshots survive clearing _pending and lost JS delivery.
// Only confirmed terminal entries are evicted. The single pending/unconfirmed
// operation is pinned; a missing receipt never proves cancellation.
- (NSDictionary *)recordReceipt:(MDXPackageTransaction *)transaction state:(NSString *)state code:(NSString *)code {
  NSAssert(NSThread.isMainThread, @"package receipt requires main thread");
  NSString *identifier = transaction->request[@"id"];
  NSMutableDictionary *receipt = [@{@"id":identifier, @"state":state, @"code":code ?: @"",
    @"kind":@"event", @"operation_state":transaction->terminal ? @"terminal" : @"pending",
    @"phase":transaction->phase ?: @"awaiting_navigation", @"seq":@(++_receiptSequence)} mutableCopy];
  if ([state isEqualToString:@"completed"]) {
    receipt[@"bytes"] = transaction->request[@"bytes"];
    receipt[@"sha256"] = transaction->request[@"sha256"];
    receipt[@"basename"] = transaction->finalName ?: @"";
  }
  NSDictionary *snapshot = [[receipt copy] autorelease];
  [receipt release];
  _receipts[identifier] = snapshot;
  if (transaction->terminal) {
    if ([state isEqualToString:@"unknown"]) {
      [_confirmedReceiptIDs removeObject:identifier];
      if (!_unconfirmedID) _unconfirmedID = [identifier copy];
    } else {
      [_confirmedReceiptIDs removeObject:identifier];
      [_confirmedReceiptIDs addObject:identifier];
      while (_confirmedReceiptIDs.count > MDXConfirmedReceiptLimit) {
        NSString *oldest = [_confirmedReceiptIDs objectAtIndex:0];
        [_receipts removeObjectForKey:oldest];
        [_confirmedReceiptIDs removeObjectAtIndex:0];
      }
    }
  }
  return snapshot;
}
- (NSDictionary *)receiptForID:(NSString *)identifier {
  NSAssert(NSThread.isMainThread, @"package status requires main thread");
  if (!MDXValidPackageID(identifier)) return nil;
  NSDictionary *record = _receipts[identifier];
  NSMutableDictionary *reply = record ? [record mutableCopy] : [@{@"id":identifier,
    @"state":@"unknown", @"code":@"operation_not_found", @"operation_state":@"not_found",
    @"phase":@"unknown", @"seq":@0} mutableCopy];
  reply[@"kind"] = @"status"; // A status snapshot must never replay a ready command.
  return [reply autorelease];
}
- (void)deliverReceipt:(NSDictionary *)receipt {
  if (![self currentPage] || !receipt) return;
  NSData *json = [NSJSONSerialization dataWithJSONObject:receipt options:0 error:nil];
  NSString *value = [[[NSString alloc] initWithData:json encoding:NSUTF8StringEncoding] autorelease];
  if (value) [_view evaluateJavaScript:[NSString stringWithFormat:@"window.dispatchEvent(new CustomEvent('mdx-package-save',{detail:%@}))",value] completionHandler:nil];
}
- (void)emit:(MDXPackageTransaction *)transaction state:(NSString *)state code:(NSString *)code {
  NSDictionary *receipt = [self recordReceipt:transaction state:state code:code];
  if (transaction->generation == _generation) [self deliverReceipt:receipt];
}
- (void)setPhase:(NSString *)phase transaction:(MDXPackageTransaction *)transaction {
  if (transaction->terminal) return;
  // Choosing a destination is a user decision without a deadline.
  if ([phase isEqualToString:@"choosing_destination"]) {
    [transaction->timer setFireDate:[NSDate distantFuture]];
  } else if ([transaction->phase isEqualToString:@"choosing_destination"]) {
    [transaction->timer setFireDate:[NSDate dateWithTimeIntervalSinceNow:180]];
  }
  [transaction->phase release]; transaction->phase = [phase copy];
  [self emit:transaction state:@"pending" code:nil];
}
- (void)finish:(MDXPackageTransaction *)transaction state:(NSString *)state code:(NSString *)code {
  if (transaction->terminal) return;
  if (transaction->preparing) {
    [self finishPreparation:transaction state:state code:code]; return;
  }
  [self retain]; [transaction retain];
  transaction->terminal = YES;
  [transaction->timer invalidate]; [transaction->timer release]; transaction->timer = nil;
  transaction->download.delegate = nil;
  NSSavePanel *panel = transaction->panel;
  transaction->panel = nil;
  // Keep the old pending slot occupied until its sheet and decision are closed.
  // Late panel callbacks observe terminal=true and cannot consume a second time.
  [transaction consumeDestination:nil];
  if (panel) { [panel cancel:nil]; [panel release]; }
  BOOL clean = atomic_load_explicit(&transaction->preparationCleanupConsumed, memory_order_acquire)
    ? atomic_load_explicit(&transaction->preparationCleanupOkay, memory_order_acquire) : [transaction cleanupOwnedStage];
  if (!clean) {
    _cleanupConfirmed = NO;
    if (![state isEqualToString:@"unknown"]) { state = @"unknown"; code = @"cleanup_unknown"; }
  }
  [transaction->phase release]; transaction->phase = [@"finished" copy];
  NSDictionary *receipt = [[self recordReceipt:transaction state:state code:code] retain];
  if (_pending == transaction) { [_pending release]; _pending = nil; }
  if (transaction->generation == _generation) [self deliverReceipt:receipt];
  [receipt release];
  [transaction release]; [self release];
}
- (void)cancel:(MDXPackageTransaction *)transaction reason:(NSString *)reason {
  if (!transaction || transaction->terminal || transaction->cancelled) return;
  [transaction retain];
  transaction->cancelled = YES;
  atomic_store_explicit(&transaction->stopRequested, true, memory_order_release);
  [self setPhase:@"cancelling" transaction:transaction];
  if (transaction->preparing) {
    [self finishPreparation:transaction state:@"cancelled" code:reason];
    [transaction release]; return;
  }
  if (transaction->verifying) { [transaction release]; return; }
  if (transaction->destinationCompletion || transaction->panel || !transaction->download) {
    // Nil resolves the outstanding destination before shutdown can stop AppKit.
    [self finish:transaction state:@"cancelled" code:reason];
  } else {
    [transaction->download cancel:^(NSData *resumeData) {
      (void)resumeData;
      [self finish:transaction state:@"cancelled" code:reason];
    }];
  }
  [transaction release];
}
- (BOOL)validRequest:(NSDictionary *)request {
  if (![request isKindOfClass:NSDictionary.class] || request.count != 6) return NO;
  for (NSString *key in @[@"id",@"blobURL",@"filename",@"sha256",@"action"])
    if (![request[key] isKindOfClass:NSString.class]) return NO;
  if (![request[@"bytes"] isKindOfClass:NSNumber.class] || CFGetTypeID((CFTypeRef)request[@"bytes"]) == CFBooleanGetTypeID()) return NO;
  NSString *identifier=request[@"id"], *blob=request[@"blobURL"], *name=request[@"filename"], *digest=request[@"sha256"];
  NSCharacterSet *hexChars = [NSCharacterSet characterSetWithCharactersInString:@"abcdef0123456789"].invertedSet;
  long long size = [request[@"bytes"] longLongValue];
  // The extension must name one of MDXSaveKinds; its bounds apply. For a
  // package this is exactly the earlier rule: more than ".qbox", 22 bytes to
  // 100 MiB.
  const MDXSaveKind *kind = MDXSaveKindForName(name);
  return MDXValidPackageID(identifier) &&
    blob.length <= 1024 && [blob hasPrefix:[@"blob:" stringByAppendingString:[_originString stringByAppendingString:@"/"]]] &&
    kind && name.length > strlen(kind->extension) + 1 && name.length <= 180 && [name isEqualToString:name.lastPathComponent] &&
    [name rangeOfCharacterFromSet:[NSCharacterSet characterSetWithCharactersInString:@"/\\:\r\n\0"]].location == NSNotFound &&
    digest.length == 64 &&
    [digest rangeOfCharacterFromSet:hexChars].location == NSNotFound && size >= kind->minimum && size <= kind->maximum &&
    [request[@"bytes"] doubleValue] == (double)size;
}
- (void)userContentController:(WKUserContentController *)controller didReceiveScriptMessage:(WKScriptMessage *)message {
  (void)controller;
  if (!NSThread.isMainThread || _closed || message.webView != _view || ![self trustedFrame:message.frameInfo] || ![self currentPage]) return;
  NSDictionary *body = message.body;
  if (![body isKindOfClass:NSDictionary.class]) return;
  if ([body[@"action"] isEqual:@"status"]) {
    if (body.count == 2 && MDXValidPackageID(body[@"id"])) [self deliverReceipt:[self receiptForID:body[@"id"]]];
    return;
  }
  if ([body[@"action"] isEqual:@"cancel"]) {
    if (_pending && [body[@"id"] isEqual:_pending->request[@"id"]]) [self cancel:_pending reason:@"requested"];
    return;
  }
  if (![body[@"action"] isEqual:@"prepare"] || ![self validRequest:body]) return;
  // Duplicate prepare is reconciliation of the original ID, never new work.
  if (_receipts[body[@"id"]]) { [self deliverReceipt:[self receiptForID:body[@"id"]]]; return; }
  MDXPackageTransaction *transaction = [[MDXPackageTransaction alloc] init];
  transaction->request = [body copy]; transaction->generation = _generation;
  transaction->kind = MDXSaveKindForName(body[@"filename"]); // validRequest found it
  if (_pending || _unconfirmedID) {
    transaction->terminal = YES; transaction->phase = [@"rejected" copy];
    [self emit:transaction state:@"failed" code:@"save_busy"]; [transaction release]; return;
  }
  _pending = transaction;
  transaction->timer = [[NSTimer scheduledTimerWithTimeInterval:180 repeats:NO block:^(NSTimer *timer) {
    (void)timer;
    [self emit:transaction state:@"unknown" code:@"save_timeout"];
    [self cancel:transaction reason:@"timeout_cancelled"];
  }] retain];
  [self emit:transaction state:@"ready" code:nil];
}
- (BOOL)matchesURL:(NSURL *)url { return _pending && [_pending->request[@"blobURL"] isEqual:url.absoluteString]; }
- (void)webView:(WKWebView *)view decidePolicyForNavigationAction:(WKNavigationAction *)action decisionHandler:(void (^)(WKNavigationActionPolicy))decision {
  if (view == _view && !_closed && [self matchesURL:action.request.URL] && [self trustedFrame:action.sourceFrame]) {
    _pending->policyMatched = YES;
    decision(action.shouldPerformDownload ? WKNavigationActionPolicyDownload : WKNavigationActionPolicyAllow); return;
  }
  if (action.targetFrame.isMainFrame && ![self matchesURL:action.request.URL]) {
    ++_generation;
    [self cancel:_pending reason:@"page_navigated"];
  }
  decision(WKNavigationActionPolicyAllow);
}
- (void)webView:(WKWebView *)view decidePolicyForNavigationResponse:(WKNavigationResponse *)response decisionHandler:(void (^)(WKNavigationResponsePolicy))decision {
  if (view == _view && !_closed && [self matchesURL:response.response.URL] && _pending->policyMatched)
    decision(WKNavigationResponsePolicyDownload);
  else decision(response.canShowMIMEType ? WKNavigationResponsePolicyAllow : WKNavigationResponsePolicyCancel);
}
- (void)adoptDownload:(WKDownload *)download {
  if (_closed || !_pending || !_pending->policyMatched || _pending->download || ![self matchesURL:download.originalRequest.URL]) {
    [download cancel:nil]; return;
  }
  _pending->download = [download retain];
  download.delegate = self;
  [self setPhase:@"awaiting_destination" transaction:_pending];
}
- (void)webView:(WKWebView *)view navigationAction:(WKNavigationAction *)action didBecomeDownload:(WKDownload *)download {
  (void)view; (void)action; [self adoptDownload:download];
}
- (void)webView:(WKWebView *)view navigationResponse:(WKNavigationResponse *)response didBecomeDownload:(WKDownload *)download {
  (void)view; (void)response; [self adoptDownload:download];
}
// The private serial queue orders terminal cleanup behind preparation. Main
// never closes or inspects descriptors beneath a blocked preparation syscall.
- (void)finishPreparation:(MDXPackageTransaction *)transaction state:(NSString *)state code:(NSString *)code {
  NSAssert(NSThread.isMainThread, @"package preparation completion requires main");
  if (transaction->terminal || transaction->preparationCleanupScheduled) return;
  transaction->preparationCleanupScheduled = YES;
  transaction->preparationTerminalState = [state copy];
  transaction->preparationTerminalCode = [code copy];
  atomic_store_explicit(&transaction->stopRequested, true, memory_order_release);
  [transaction retain];
  [transaction consumeDestination:nil]; // may reenter didFail; scheduled is set
  dispatch_async(transaction->preparationQueue, ^{
    @autoreleasepool {
      BOOL clean = [transaction cleanupOwnedStage];
      if (transaction->verifiedFD >= 0) { close(transaction->verifiedFD); transaction->verifiedFD = -1; }
      if (transaction->stageFD >= 0) { close(transaction->stageFD); transaction->stageFD = -1; }
      if (transaction->parentFD >= 0) { close(transaction->parentFD); transaction->parentFD = -1; }
      atomic_store_explicit(&transaction->preparationCleanupOkay, clean, memory_order_release);
      atomic_store_explicit(&transaction->preparationCleanupConsumed, true, memory_order_release);
      dispatch_semaphore_signal(transaction->preparationBarrier);
      dispatch_async(dispatch_get_main_queue(), ^{
        transaction->preparing = NO;
        [self finish:transaction state:clean ? transaction->preparationTerminalState : @"unknown"
                code:clean ? transaction->preparationTerminalCode : @"preparation_cleanup_unknown"];
        [transaction release];
      });
    }
  });
}
- (BOOL)prepareTransaction:(MDXPackageTransaction *)transaction destination:(NSURL *)destination {
  return [transaction prepareDestination:destination];
}
- (void)beginDestinationPreparation:(MDXPackageTransaction *)transaction destination:(NSURL *)destination {
  NSAssert(NSThread.isMainThread, @"package preparation start requires main");
  transaction->preparing = YES; // publish before the worker can run
  [self setPhase:@"preparing_destination" transaction:transaction];
  [transaction retain];
  dispatch_async(transaction->preparationQueue, ^{
    @autoreleasepool {
      BOOL prepared = [self prepareTransaction:transaction destination:destination];
      dispatch_async(dispatch_get_main_queue(), ^{
        if (transaction->terminal || transaction->preparationCleanupScheduled) {
          // Cancellation already queued cleanup behind this worker.
        } else if (_closed || transaction->cancelled || _pending != transaction || transaction->generation != _generation) {
          [self cancel:transaction reason:@"cancelled_before_destination"];
        } else if (!prepared) {
          [self finishPreparation:transaction state:@"failed" code:@"destination_unavailable_or_exists"];
        } else {
          transaction->preparing = NO; // transfer FD ownership to download phase
          [self setPhase:@"downloading" transaction:transaction];
          [transaction consumeDestination:[NSURL fileURLWithPath:[transaction->stagePath stringByAppendingPathComponent:@(transaction->kind->staged)]]];
        }
        [transaction release];
      });
    }
  });
}
- (void)completeDestinationSelection:(MDXPackageTransaction *)transaction result:(NSModalResponse)result destination:(NSURL *)destination {
  NSAssert(NSThread.isMainThread, @"package chooser completion requires main");
  if (transaction->terminal || transaction->selectionCompleted) return;
  transaction->selectionCompleted = YES;
  NSURL *selected = [[destination copy] autorelease];
  NSSavePanel *panel = transaction->panel;
  transaction->panel = nil;
  [transaction retain];
  // AppKit must regain control before sheet release and any filesystem IO.
  // A selected-file grant is not assumed to grant its parent directory too.
  dispatch_async(dispatch_get_main_queue(), ^{
    if (panel) { [panel orderOut:nil]; [panel release]; }
    if (transaction->terminal) {
      // Close/cancel may have resolved the destination before this turn.
    } else if (result != NSModalResponseOK || _closed || transaction->cancelled || _pending != transaction || transaction->generation != _generation) {
      [self cancel:transaction reason:@"picker_cancelled"];
    } else [self beginDestinationPreparation:transaction destination:selected];
    [transaction release];
  });
}
// A private factoring seam lets hidden tests substitute a destination chooser;
// the production C API exposes no chooser/path injection to web content.
- (void)chooseDestination:(MDXPackageTransaction *)transaction {
  NSWindow *window = _window;
  if (!window.isVisible || window.attachedSheet || NSApp.activationPolicy == NSApplicationActivationPolicyProhibited) {
    transaction->cancelled = YES;
    [self finish:transaction state:@"cancelled" code:@"save_panel_unavailable"]; return;
  }
  [self setPhase:@"choosing_destination" transaction:transaction];
  transaction->panel = [[NSSavePanel savePanel] retain];
  transaction->panel.nameFieldStringValue = transaction->request[@"filename"];
  transaction->panel.allowedFileTypes = @[@(transaction->kind->extension)];
  transaction->panel.canCreateDirectories = YES;
  [transaction->panel beginSheetModalForWindow:window completionHandler:^(NSModalResponse result) {
    if (transaction->terminal) return;
    [self completeDestinationSelection:transaction result:result destination:transaction->panel.URL];
  }];
}
- (void)download:(WKDownload *)download decideDestinationUsingResponse:(NSURLResponse *)response suggestedFilename:(NSString *)filename completionHandler:(void (^)(NSURL *))completion {
  (void)response; (void)filename;
  MDXPackageTransaction *transaction = [_pending retain];
  if (_closed || !transaction || transaction->download != download || transaction->destinationCalled || transaction->cancelled) { completion(nil); [transaction release]; return; }
  transaction->destinationCalled = YES;
  transaction->destinationCompletion = [completion copy];
  [self chooseDestination:transaction];
  [transaction release];
}
- (NSString *)verifyTransaction:(MDXPackageTransaction *)transaction { return [transaction verifyDownloadedBytes]; }
- (void)downloadDidFinish:(WKDownload *)download {
  MDXPackageTransaction *transaction = _pending;
  if (!transaction || transaction->download != download || transaction->terminal || transaction->verifying || transaction->preparing) return;
  transaction->verifying = YES;
  [self setPhase:@"verifying" transaction:transaction];
  [transaction retain];
  dispatch_async(dispatch_get_global_queue(QOS_CLASS_UTILITY, 0), ^{
    @autoreleasepool {
      NSString *error = [[self verifyTransaction:transaction] copy];
      // Cancellation cleanup is filesystem-only and must not wait for a UI
      // completion that an orderly Quit may never execute. ObjC owner/panel
      // final release stays in the main-queue completion (or process teardown).
      if (atomic_load_explicit(&transaction->stopRequested, memory_order_acquire)) [transaction cleanupOwnedStage];
      atomic_store_explicit(&transaction->workerFinished, true, memory_order_release);
      dispatch_semaphore_signal(transaction->workerBarrier);
      dispatch_async(dispatch_get_main_queue(), ^{
        if (atomic_load_explicit(&transaction->cleanupStarted, memory_order_acquire) &&
            !atomic_load_explicit(&transaction->cleanupFinished, memory_order_acquire)) {
          // A timed-out Stop may have returned while its cleanup worker is
          // still active. That worker owns the later terminal callback.
        } else if (transaction->cancelled || _closed) {
          [self finish:transaction state:@"cancelled" code:@"cancelled_before_commit"];
        } else if (error) {
          [self finish:transaction state:@"failed" code:error];
        } else {
          [self setPhase:@"committing" transaction:transaction];
          NSString *commitError = [transaction commitVerifiedBytes];
          [self finish:transaction state:commitError ? ([commitError isEqual:@"commit_unconfirmed"] ? @"unknown" : @"failed") : @"completed" code:commitError];
        }
        [error release]; [transaction release];
      });
    }
  });
}
- (void)download:(WKDownload *)download didFailWithError:(NSError *)error resumeData:(NSData *)resumeData {
  (void)resumeData;
  MDXPackageTransaction *transaction = _pending;
  if (!transaction || transaction->download != download || transaction->terminal || transaction->verifying) return;
  [self finish:transaction state:transaction->cancelled ? @"cancelled" : @"failed"
          code:transaction->cancelled ? @"native_cancelled" : [NSString stringWithFormat:@"native_%ld",(long)error.code]];
}
- (BOOL)close {
  NSAssert(NSThread.isMainThread, @"package save teardown requires main thread");
  if (_closed) return _cleanupConfirmed;
  [self retain];
  _closed = YES; ++_generation;
  MDXPackageTransaction *transaction = [_pending retain];
  [self cancel:transaction reason:@"owner_closed"];
  if (transaction && transaction->preparing) {
    // Queue cleanup does not depend on a UI reply. An uninterruptible open
    // may outlive Quit's bounded wait, which must report cleanup_unknown.
    dispatch_time_t deadline = dispatch_time(DISPATCH_TIME_NOW, 2LL * NSEC_PER_SEC);
    BOOL done = atomic_load_explicit(&transaction->preparationCleanupConsumed, memory_order_acquire);
    if (!done) done = dispatch_semaphore_wait(transaction->preparationBarrier, deadline) == 0;
    if (!done || !atomic_load_explicit(&transaction->preparationCleanupOkay, memory_order_acquire)) _cleanupConfirmed = NO;
  } else if (transaction && transaction->verifying) {
    // Bound the wait. Never close a descriptor that the worker may still read,
    // or allow a commit to race cleanup. Cancellation was published above.
    dispatch_time_t deadline = dispatch_time(DISPATCH_TIME_NOW, 2LL * NSEC_PER_SEC);
    BOOL finished = atomic_load_explicit(&transaction->workerFinished, memory_order_acquire);
    if (!finished) finished = dispatch_semaphore_wait(transaction->workerBarrier, deadline) == 0;
    if (finished) {
      // The verifier may have completed just before cancellation was published.
      // Confirm cleanup on a worker too, under the SAME total wait deadline.
      [transaction retain];
      atomic_store_explicit(&transaction->cleanupStarted, true, memory_order_release);
      dispatch_async(dispatch_get_global_queue(QOS_CLASS_UTILITY, 0), ^{
        @autoreleasepool {
          BOOL clean = [transaction cleanupOwnedStage];
          atomic_store_explicit(&transaction->cleanupOkay, clean, memory_order_release);
          atomic_store_explicit(&transaction->cleanupFinished, true, memory_order_release);
          dispatch_semaphore_signal(transaction->cleanupBarrier);
          // Keep ObjC transaction/WebKit final releases on the main thread.
          dispatch_async(dispatch_get_main_queue(), ^{
            [self finish:transaction state:@"cancelled" code:@"owner_closed"];
            [transaction release];
          });
        }
      });
      if (dispatch_semaphore_wait(transaction->cleanupBarrier, deadline) != 0 ||
          !atomic_load_explicit(&transaction->cleanupOkay, memory_order_acquire)) _cleanupConfirmed = NO;
    } else _cleanupConfirmed = NO;
  } else if (transaction && !transaction->terminal && transaction->stageFD >= 0) {
    // WK cancellation may require a later AppKit callback. Do not claim its
    // in-progress partial file is already cleaned, and never unlink it racing IO.
    _cleanupConfirmed = NO;
  }
  [transaction release];
  [[NSNotificationCenter defaultCenter] removeObserver:self name:NSWindowWillCloseNotification object:_window];
  if (_view.navigationDelegate == self) _view.navigationDelegate = nil;
  if (_handlerAttached) {
    [_view.configuration.userContentController removeScriptMessageHandlerForName:MDXPackageHandler];
    _handlerAttached = NO;
  }
  if (objc_getAssociatedObject(_view, &MDXPackageOwnerKey) == self)
    objc_setAssociatedObject(_view, &MDXPackageOwnerKey, nil, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
  [_view release]; _view = nil;
  [_window release]; _window = nil;
  BOOL result = _cleanupConfirmed;
  [self release];
  return result;
}
- (void)dealloc {
  [_pending release]; [_origin release]; [_originString release];
  [_receipts release]; [_confirmedReceiptIDs release]; [_unconfirmedID release]; [super dealloc];
}
@end

int CgoPackageDownloadInstall(void *browser, const char *origin, void **owned) {
  if (!NSThread.isMainThread || !browser || !origin || !owned) return 1;
  *owned = NULL;
  WKWebView *view = (WKWebView *)browser;
  if (view.navigationDelegate || objc_getAssociatedObject(view, &MDXPackageOwnerKey)) return 2;
  NSString *value = [NSString stringWithUTF8String:origin];
  NSURL *url = [NSURL URLWithString:value];
  if (![url.scheme isEqual:@"http"] || ![url.host isEqual:@"127.0.0.1"] || url.port.integerValue < 1 || url.port.integerValue > 65535 || url.path.length) return 3;
  MDXPackageOwner *owner = [[MDXPackageOwner alloc] initWithView:view origin:value];
  if (![owner attach]) { [owner close]; [owner release]; return 4; }
  *owned = owner; // +1 independent ownership transferred to Go, not an engine handle
  return 0;
}

int CgoPackageDownloadClose(void *owned) {
  if (!owned) return 1;
  MDXPackageOwner *owner = (MDXPackageOwner *)owned;
  BOOL clean = [owner close];
  [owner release];
  return clean ? 1 : 0;
}
