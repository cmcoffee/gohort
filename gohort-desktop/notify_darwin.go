//go:build darwin

package main

// A page's notifications on macOS.
//
// WebKit in an app has no Notification API: window.Notification is absent,
// so gohort's "tell me when something waits for my answer" said this window
// could not notify. The shim (popup_shim.js) supplies one that posts here
// (NOTIFY_PATH), and this hands it to the system's notification center:
// macOS asks the person once whether Gohort may notify, shows each one as a
// real notification, and a click on one brings Gohort to the front.
//
// The notification center only serves an app bundle (Gohort.app): a bare
// binary has no identity to ask permission for, and asking from one is an
// exception, not an error. So with no bundle the answer is "unsupported",
// and the page says so, as it did before.

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa -framework UserNotifications
#import <Cocoa/Cocoa.h>
#import <UserNotifications/UserNotifications.h>
#include <stdlib.h>
#include <string.h>

// A click on a notification brings the app forward, and a notification that
// arrives while Gohort is in front still shows (the page sends one only
// when it does not have the person's attention).
@interface GohortNotifyDelegate : NSObject <UNUserNotificationCenterDelegate>
@end

@implementation GohortNotifyDelegate
- (void)userNotificationCenter:(UNUserNotificationCenter *)center
       willPresentNotification:(UNNotification *)notification
         withCompletionHandler:(void (^)(UNNotificationPresentationOptions))completionHandler {
    if (@available(macOS 11.0, *)) {
        completionHandler(UNNotificationPresentationOptionBanner | UNNotificationPresentationOptionSound);
    } else {
        completionHandler(UNNotificationPresentationOptionAlert | UNNotificationPresentationOptionSound);
    }
}
- (void)userNotificationCenter:(UNUserNotificationCenter *)center
didReceiveNotificationResponse:(UNNotificationResponse *)response
         withCompletionHandler:(void (^)(void))completionHandler {
    dispatch_async(dispatch_get_main_queue(), ^{
        [NSApp activateIgnoringOtherApps:YES];
        for (NSWindow *w in [NSApp windows]) {
            if ([w isMiniaturized]) {
                [w deminiaturize:nil];
            }
        }
    });
    completionHandler();
}
@end

// notifyCenter is the notification center with the delegate in place, or nil
// outside an app bundle (see the file's comment).
static UNUserNotificationCenter *notifyCenter(void) {
    static UNUserNotificationCenter *center = nil;
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        if (@available(macOS 10.14, *)) {
        } else {
            return; // the notification center came in 10.14
        }
        NSBundle *b = [NSBundle mainBundle];
        if (![b bundleIdentifier] || ![[b bundlePath] hasSuffix:@".app"]) {
            return;
        }
        center = [UNUserNotificationCenter currentNotificationCenter];
        // The center keeps its delegate weakly: this one lives for the
        // process.
        center.delegate = [[GohortNotifyDelegate alloc] init];
    });
    return center;
}

// The answers, as the page's Notification.permission reads them.
enum { notifyDefault = 0, notifyGranted = 1, notifyDenied = 2, notifyUnsupported = -1 };

static int notifyStatus(void) {
    @autoreleasepool {
        UNUserNotificationCenter *center = notifyCenter();
        if (!center) {
            return notifyUnsupported;
        }
        __block int out = notifyDefault;
        dispatch_semaphore_t done = dispatch_semaphore_create(0);
        [center getNotificationSettingsWithCompletionHandler:^(UNNotificationSettings *s) {
            switch (s.authorizationStatus) {
            case UNAuthorizationStatusNotDetermined:
                out = notifyDefault;
                break;
            case UNAuthorizationStatusDenied:
                out = notifyDenied;
                break;
            default: // authorized, provisional
                out = notifyGranted;
                break;
            }
            dispatch_semaphore_signal(done);
        }];
        dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_SEC));
        dispatch_release(done);
        return out;
    }
}

// notifyAsk asks the person, through macOS, whether Gohort may notify, and
// waits for the answer. An error (an unsigned app, for one) comes back in
// *err, for the log; free it.
static int notifyAsk(char **err) {
    @autoreleasepool {
        UNUserNotificationCenter *center = notifyCenter();
        if (!center) {
            return notifyUnsupported;
        }
        __block int out = notifyDenied;
        __block char *msg = NULL;
        dispatch_semaphore_t done = dispatch_semaphore_create(0);
        [center requestAuthorizationWithOptions:(UNAuthorizationOptionAlert | UNAuthorizationOptionSound)
                              completionHandler:^(BOOL granted, NSError *e) {
            out = granted ? notifyGranted : notifyDenied;
            if (e) {
                msg = strdup([[e localizedDescription] UTF8String]);
            }
            dispatch_semaphore_signal(done);
        }];
        // The person may take a while to answer the system's prompt.
        dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 300 * NSEC_PER_SEC));
        dispatch_release(done);
        *err = msg;
        return out;
    }
}

// notifySend shows one notification. A tag replaces the one shown under the
// same tag, as the web's does; with none, each is its own.
static char *notifySend(const char *title, const char *body, const char *tag) {
    @autoreleasepool {
        UNUserNotificationCenter *center = notifyCenter();
        if (!center) {
            return strdup("notifications need Gohort.app");
        }
        UNMutableNotificationContent *c = [[[UNMutableNotificationContent alloc] init] autorelease];
        c.title = [NSString stringWithUTF8String:title];
        c.body = [NSString stringWithUTF8String:body];
        c.sound = [UNNotificationSound defaultSound];
        NSString *ident = [NSString stringWithUTF8String:tag];
        if ([ident length] == 0) {
            ident = [[NSUUID UUID] UUIDString];
        }
        UNNotificationRequest *req = [UNNotificationRequest requestWithIdentifier:ident content:c trigger:nil];
        __block char *msg = NULL;
        dispatch_semaphore_t done = dispatch_semaphore_create(0);
        [center addNotificationRequest:req withCompletionHandler:^(NSError *e) {
            if (e) {
                msg = strdup([[e localizedDescription] UTF8String]);
            }
            dispatch_semaphore_signal(done);
        }];
        dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_SEC));
        dispatch_release(done);
        return msg;
    }
}
*/
import "C"

import (
	"errors"
	"unsafe"

	"github.com/cmcoffee/gohort/gohort-desktop/core"
)

// notifyPermissionName is a C answer as Notification.permission says it.
func notifyPermissionName(n C.int) string {
	switch n {
	case C.notifyGranted:
		return "granted"
	case C.notifyDenied:
		return "denied"
	case C.notifyUnsupported:
		return "unsupported"
	}
	return "default"
}

// notifyPermission is where macOS stands on Gohort notifying, without
// asking.
func notifyPermission() string { return notifyPermissionName(C.notifyStatus()) }

// notifyAsk asks the person (macOS shows its own prompt, once) and returns
// the answer.
func notifyAsk() string {
	var cerr *C.char
	n := C.notifyAsk(&cerr)
	if cerr != nil {
		core.Warn("[gohort-desktop] notifications: macOS refused to ask: %s", C.GoString(cerr))
		C.free(unsafe.Pointer(cerr))
	}
	return notifyPermissionName(n)
}

// notifySend shows a notification.
func notifySend(title, body, tag string) error {
	ct, cb, ctag := C.CString(title), C.CString(body), C.CString(tag)
	defer C.free(unsafe.Pointer(ct))
	defer C.free(unsafe.Pointer(cb))
	defer C.free(unsafe.Pointer(ctag))
	if cerr := C.notifySend(ct, cb, ctag); cerr != nil {
		msg := C.GoString(cerr)
		C.free(unsafe.Pointer(cerr))
		return errors.New(msg)
	}
	return nil
}
