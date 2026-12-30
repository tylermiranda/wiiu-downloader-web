#-------------------------------------------------------------------------------
.SUFFIXES:
#-------------------------------------------------------------------------------

ifeq ($(strip $(DEVKITPRO)),)
$(error "Please set DEVKITPRO in your environment.")
endif

TOPDIR ?= $(CURDIR)
include $(DEVKITPRO)/wut/share/wut_rules

TARGET      := wiiu-autoinstaller
BUILD       := build
SOURCES     := source
INCLUDES    :=

APP_NAME       := Wii U Auto-Installer
APP_SHORTNAME  := WiiUAutoInstall
APP_AUTHOR     := tylermiranda

CFLAGS   := $(MACHDEP) -O2 -Wall -Wextra -Werror=stack-usage=8192 -D__WIIU__ -D__WUT__ $(INCLUDE)
CXXFLAGS := $(CFLAGS) -std=gnu++20 -fno-exceptions -fno-rtti
ASFLAGS  := $(ARCH)
LDFLAGS  := $(ARCH) $(RPXSPECS) -Wl,-Map,$(notdir $*.map)

LIBS    := -lmocha -lwut -lm
LIBDIRS := $(WUT_ROOT) $(WUT_ROOT)/usr $(DEVKITPRO)/portlibs/wiiu

#-------------------------------------------------------------------------------
ifneq ($(BUILD),$(notdir $(CURDIR)))
#-------------------------------------------------------------------------------

export OUTPUT   := $(CURDIR)/$(TARGET)
export TOPDIR   := $(CURDIR)
export VPATH    := $(foreach dir,$(SOURCES),$(CURDIR)/$(dir))
export DEPSDIR  := $(CURDIR)/$(BUILD)

CFILES   := $(foreach dir,$(SOURCES),$(notdir $(wildcard $(dir)/*.c)))
CPPFILES := $(foreach dir,$(SOURCES),$(notdir $(wildcard $(dir)/*.cpp)))

export LD := $(CXX)
export OFILES := $(CPPFILES:.cpp=.o) $(CFILES:.c=.o)
export INCLUDE := $(foreach dir,$(INCLUDES),-I$(CURDIR)/$(dir)) \
                  $(foreach dir,$(LIBDIRS),-I$(dir)/include)
export LIBPATHS := $(foreach dir,$(LIBDIRS),-L$(dir)/lib)

.PHONY: $(BUILD) clean all

all: $(BUILD)

$(BUILD):
	@[ -d $@ ] || mkdir -p $@
	@$(MAKE) --no-print-directory -C $(BUILD) -f $(CURDIR)/Makefile

clean:
	@rm -fr $(BUILD) $(TARGET).rpx $(TARGET).elf $(TARGET).wuhb

#-------------------------------------------------------------------------------
else
#-------------------------------------------------------------------------------

DEPENDS := $(OFILES:.o=.d)

$(OUTPUT).wuhb: $(OUTPUT).rpx
	wuhbtool $< $@ --name="$(APP_NAME)" --short-name="$(APP_SHORTNAME)" --author="$(APP_AUTHOR)" --icon=$(CURDIR)/icon.png

$(OUTPUT).rpx: $(OUTPUT).elf

$(OUTPUT).elf: $(OFILES)

-include $(DEPENDS)

#-------------------------------------------------------------------------------
endif
#-------------------------------------------------------------------------------
